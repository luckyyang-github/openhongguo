package cliapp

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/beilunyang/openhongguo/internal/media"
	"github.com/beilunyang/openhongguo/sdk"
	"github.com/beilunyang/openhongguo/sdk/model"
)

// cmdDownload saves several episodes of a series, f.jobs at a time.
func cmdDownload(ctx context.Context, args []string, d Dependencies) error {
	if err := requireService(d); err != nil {
		return err
	}
	if d.Media == nil {
		return errors.New("media launcher is not configured")
	}
	f, err := parseFlags(args)
	if err != nil {
		return err
	}
	if len(f.rest) != 1 {
		return usage("download needs one series ID, title or Hongguo detail URL")
	}
	arg := strings.TrimSpace(f.rest[0])
	fromURL := strings.Contains(arg, "://")
	if fromURL {
		arg, err = detailURLID(arg)
		if err != nil {
			return err
		}
	}
	id, title, err := resolveSeries(ctx, d, arg, f.pick)
	if err != nil {
		return err
	}
	mergeAll := f.episodes == "" && (fromURL || f.merge != "")
	total := 0
	if series, err := d.Service.GetSeries(ctx, id); err == nil {
		if err := requireVideo(series); err != nil {
			return err
		}
		if title == "" {
			title = series.Title
		}
		total = series.EpisodeCount
	} else if mergeAll {
		return err
	}
	page, err := d.Service.ListEpisodes(ctx, id, sdk.EpisodeOptions{})
	if err != nil {
		return err
	}
	if mergeAll && (total == 0 || total != len(page.Items) || page.HasMore) {
		return fmt.Errorf("incomplete episode list: received %d of %d episodes", len(page.Items), total)
	}
	available := max(total, len(page.Items))
	for _, episode := range page.Items {
		available = max(available, episode.Number)
	}
	numbers, err := parseEpisodeRange(f.episodes, available)
	if err != nil {
		return err
	}
	dir := f.dir
	if dir == "" {
		dir = safeFileName(title)
		if dir == "" {
			dir = id
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	width := len(strconv.Itoa(available))
	if width < 3 {
		width = 3
	}

	if fromURL && mergeAll && f.merge == "" {
		f.merge = filepath.Join(dir, "全集.mp4")
	}
	selected := make([]episodeTarget, 0, len(numbers))
	files := make([]media.EpisodeFile, 0, len(numbers))
	for _, n := range numbers {
		episode, ok := findEpisode(page.Items, n)
		if !ok {
			episode.Number = n
		}
		if f.merge != "" {
			if err := catalogEpisodeError(episode); err != nil {
				return err
			}
		}
		name := fmt.Sprintf("第%0*d集.mp4", width, n)
		selected = append(selected, episodeTarget{episode, filepath.Join(dir, name)})
		files = append(files, media.EpisodeFile{Name: name, ExpectedDuration: episode.Duration})
	}
	if err := cleanDownloadParts(dir); err != nil {
		return err
	}
	if err := downloadEpisodes(ctx, d, selected, f.jobs, f.quality, f.retryFor, time.Minute); err != nil {
		return err
	}
	if f.merge != "" {
		if err := media.Concat(ctx, dir, files, f.merge); err != nil {
			return err
		}
		fmt.Fprintf(d.Stdout, "merged\t%s\t%d episodes\n", f.merge, len(files))
	}
	return nil
}

type episodeTarget struct {
	episode model.Episode
	path    string
}

func catalogEpisodeError(episode model.Episode) error {
	if episode.ID == "" {
		return fmt.Errorf("episode %d is missing from the catalog", episode.Number)
	}
	if !episode.Playable {
		return fmt.Errorf("episode %d is unavailable for playback", episode.Number)
	}
	return nil
}

func downloadEpisodeBatch(ctx context.Context, d Dependencies, targets []episodeTarget, workers int, quality string) map[int]error {
	var mu sync.Mutex
	remaining := targets
	var waiting, retries []episodeTarget
	failures := make(map[int]error)
	next := func() (episodeTarget, bool) {
		mu.Lock()
		defer mu.Unlock()
		queue := &remaining
		if len(retries) > 0 {
			queue = &retries
		}
		if ctx.Err() != nil || len(*queue) == 0 {
			return episodeTarget{}, false
		}
		target := (*queue)[0]
		*queue = (*queue)[1:]
		return target, true
	}

	var wg sync.WaitGroup
	for i := 0; i < min(workers, len(targets)); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			worker := d
			var log strings.Builder
			worker.Stderr = &log
			for target, ok := next(); ok; target, ok = next() {
				number := target.episode.Number
				written, skipped, err := downloadEpisode(ctx, worker, target.episode, target.path, quality)
				mu.Lock()
				fmt.Fprint(d.Stderr, log.String())
				log.Reset()
				if ctx.Err() == nil || err == nil {
					if failures[number] == nil && errors.Is(err, sdk.ErrAnonymousLimited) {
						waiting = append(waiting, target)
					}
					// Only a newly saved episode demonstrates recovery. Each waiting
					// episode stays in failures until its one retry finishes.
					if err == nil && !skipped {
						retries = append(retries, waiting...)
						waiting = nil
					}
					recordEpisode(failures, d, target, written, skipped, err)
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return failures
}

func recordEpisode(failures map[int]error, d Dependencies, target episodeTarget, written int64, skipped bool, err error) {
	number := target.episode.Number
	if err != nil {
		failures[number] = err
		fmt.Fprintf(d.Stderr, "ohg: episode %d: %v\n", number, err)
		return
	}
	delete(failures, number)
	if skipped {
		fmt.Fprintf(d.Stdout, "%d\t%s\texists\n", number, target.path)
	} else {
		fmt.Fprintf(d.Stdout, "%d\t%s\t%d\n", number, target.path, written)
	}
}

func onlyEmptyPlayback(failures map[int]error) bool {
	for _, err := range failures {
		if !errors.Is(err, sdk.ErrAnonymousLimited) {
			return false
		}
	}
	return len(failures) > 0
}

func downloadEpisodes(ctx context.Context, d Dependencies, targets []episodeTarget, workers int, quality string, retryFor, initialDelay time.Duration) error {
	failures := downloadEpisodeBatch(ctx, d, targets, workers, quality)
	if retryFor > 0 && onlyEmptyPlayback(failures) {
		recovery, cancel := context.WithTimeout(ctx, retryFor)
		defer cancel()
		delay := initialDelay
		next := 0
		for recovery.Err() == nil && onlyEmptyPlayback(failures) {
			// Rotate across unresolved episodes so that one unavailable model
			// cannot hide the recovery of all the others.
			for failures[targets[next].episode.Number] == nil {
				next = (next + 1) % len(targets)
			}
			probe := targets[next]
			next = (next + 1) % len(targets)
			fmt.Fprintf(d.Stderr, "ohg: waiting for playback (episode %d, backoff %s)\n", probe.episode.Number, delay)
			timer := time.NewTimer(delay)
			select {
			case <-recovery.Done():
				timer.Stop()
			case <-timer.C:
			}
			if recovery.Err() != nil {
				break
			}
			written, skipped, err := downloadEpisode(recovery, d, probe.episode, probe.path, quality)
			if err != nil && recovery.Err() != nil {
				break
			}
			recordEpisode(failures, d, probe, written, skipped, err)
			if err != nil || skipped {
				delay = min(2*delay, 8*initialDelay)
				continue
			}
			// A newly saved probe ends the wait. Let healthy downloads finish
			// under the caller's context even if the recovery deadline passes.
			pending := make([]episodeTarget, 0, len(failures))
			for _, target := range targets {
				if failures[target.episode.Number] != nil {
					pending = append(pending, target)
				}
			}
			failures = downloadEpisodeBatch(ctx, d, pending, workers, quality)
			delay = initialDelay
		}
		if recovery.Err() == context.DeadlineExceeded && ctx.Err() == nil {
			// Another invocation may have finished a missing episode while we waited.
			for _, target := range targets {
				if failures[target.episode.Number] == nil {
					continue
				}
				exists, err := existingEpisode(target.path)
				if exists || err != nil {
					recordEpisode(failures, d, target, 0, exists, err)
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(failures) == 0 {
		return nil
	}

	var missing []int
	for number := range failures {
		missing = append(missing, number)
	}
	sort.Ints(missing)
	var ranges []string
	for i := 0; i < len(missing); i++ {
		first := missing[i]
		for i+1 < len(missing) && missing[i+1] == missing[i]+1 {
			i++
		}
		span := strconv.Itoa(first)
		if missing[i] != first {
			span += "-" + strconv.Itoa(missing[i])
		}
		ranges = append(ranges, span)
	}
	message := fmt.Sprintf("%d of %d episodes failed; missing episodes: %s", len(missing), len(targets), strings.Join(ranges, ","))
	if onlyEmptyPlayback(failures) {
		return fmt.Errorf("%s: %w", message, sdk.ErrAnonymousLimited)
	}
	return errors.New(message)
}

// detailURLID reads the catalog ID locally, preserving every decimal digit.
func detailURLID(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil ||
		(!strings.EqualFold(u.Host, "hongguoduanju.com") && !strings.EqualFold(u.Host, "www.hongguoduanju.com")) ||
		strings.TrimSuffix(u.Path, "/") != "/detail" {
		return "", usage("expected a hongguoduanju.com/detail URL with a series_id")
	}
	ids := u.Query()["series_id"]
	if len(ids) != 1 {
		return "", usage("detail URL needs exactly one series_id")
	}
	return validateID(ids[0])
}

func existingEpisode(path string) (bool, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return false, fmt.Errorf("invalid existing episode file %s", path)
	}
	return true, nil
}

// downloadEpisode saves one episode to path through a .part file, so path
// only ever holds a complete episode. An existing path is skipped.
func downloadEpisode(ctx context.Context, d Dependencies, episode model.Episode, path, quality string) (written int64, skipped bool, err error) {
	if exists, err := existingEpisode(path); exists || err != nil {
		return 0, exists, err
	}
	if err := catalogEpisodeError(episode); err != nil {
		return 0, false, err
	}
	pb, err := d.Service.ResolvePlayback(ctx, episode.ID, sdk.PlaybackOptions{})
	if err != nil && !(errors.Is(err, sdk.ErrDRMProtected) && pb != nil) {
		return 0, false, err
	}
	stream, err := pb.Select(quality)
	if err != nil {
		return 0, false, usage("%s", err.Error())
	}
	key := ""
	if pb.Protected {
		k, err := sdk.ContentKey(pb)
		if err != nil {
			return 0, false, drmError(pb)
		}
		key = k.Hex
	}
	part, cleanup, err := newDownloadPart(filepath.Dir(path))
	if err != nil {
		return 0, false, err
	}
	defer cleanup()
	written, err = withBackup(ctx, d, stream, func(url string) (int64, error) {
		n, err := saveStream(ctx, d, url, pb.AudioURL, key, pb.Protected, part, 0)
		if err != nil || n > 0 {
			return n, err
		}
		// The backup writer needs a fresh destination after an empty CDN file.
		if err := os.Remove(part); err != nil && !errors.Is(err, os.ErrNotExist) {
			return 0, err
		}
		return 0, fmt.Errorf("episode %d download was empty", episode.Number)
	})
	if err != nil {
		return 0, false, err
	}
	if err := media.PublishFile(part, path); err != nil {
		if errors.Is(err, os.ErrExist) {
			if exists, statErr := existingEpisode(path); exists || statErr != nil {
				return 0, exists, statErr
			}
		}
		return 0, false, err
	}
	return written, false, nil
}

// parseEpisodeRange reads "1-10,12" into sorted, distinct episode numbers.
// An empty spec means every episode.
func parseEpisodeRange(spec string, total int) ([]int, error) {
	if strings.TrimSpace(spec) == "" {
		all := make([]int, total)
		for i := range all {
			all[i] = i + 1
		}
		return all, nil
	}
	seen := map[int]bool{}
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		lo, hi, isRange := strings.Cut(part, "-")
		from, err1 := strconv.Atoi(strings.TrimSpace(lo))
		to := from
		var err2 error
		if isRange {
			to, err2 = strconv.Atoi(strings.TrimSpace(hi))
		}
		if err1 != nil || err2 != nil || from < 1 || to < from {
			return nil, usage("episodes must look like 1-10,12, got %q", part)
		}
		if to > total {
			return nil, usage("the series has %d episodes, got %q", total, part)
		}
		for n := from; n <= to; n++ {
			seen[n] = true
		}
	}
	out := make([]int, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Ints(out)
	return out, nil
}

// safeFileName drops characters that are not allowed in a file name on
// common file systems.
func safeFileName(s string) string {
	s = strings.Map(func(r rune) rune {
		switch r {
		case '/', '\\', ':', '*', '?', '"', '<', '>', '|':
			return '_'
		}
		if r < 0x20 {
			return -1
		}
		return r
	}, s)
	return strings.Trim(strings.TrimSpace(s), ".")
}
