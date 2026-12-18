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
	// Checked before resolving a title, which may search or prompt.
	if f.noMerge && f.merge != "" {
		return usage("--merge and --no-merge are mutually exclusive")
	}
	if f.mergeName != "" {
		if f.merge != "" || f.noMerge {
			return usage("--merge-name excludes --merge and --no-merge")
		}
		if f.mergeName, err = mergeStem(f.mergeName); err != nil {
			return err
		}
	}
	if len(f.rest) != 1 {
		return usage("download needs one series ID, title or Hongguo detail URL")
	}
	// Checked before the first request, which registers a device when none
	// is on disk.
	rotation := newDeviceRotation(ctx, d, f.resets)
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
	// A whole-series download is joined into one file however the series was
	// named: a detail URL, an ID and a title all address the same episodes.
	// Merging needs the full catalog up front; --no-merge keeps the lenient
	// path that saves whatever episodes are available.
	mergeAll := f.episodes == "" && !f.noMerge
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

	// A named merge keeps its episodes in a directory of the same name next
	// to the merged file, so seasons that share --dir never pick up each
	// other's episodes, interrupted parts or re-encode originals/.
	episodeDir := dir
	if f.mergeName != "" {
		f.merge = filepath.Join(dir, f.mergeName+".mp4")
		episodeDir = filepath.Join(dir, f.mergeName)
	} else if mergeAll && f.merge == "" {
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
		selected = append(selected, episodeTarget{episode, filepath.Join(episodeDir, name)})
		files = append(files, media.EpisodeFile{Name: name, ExpectedDuration: episode.Duration})
	}
	var parts []mergePart
	downloads := selected
	if f.merge != "" {
		// A part already on disk was merged by an earlier run, which may
		// also have deleted its episodes: skip it, so that run can resume
		// without fetching them again. With every part on disk there is
		// nothing left to do.
		all := mergeParts(f.merge, numbers, width)
		var done []string
		downloads = nil
		for _, part := range all {
			if _, err := os.Lstat(part.output); err == nil {
				done = append(done, part.output)
				continue
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
			parts = append(parts, part)
			downloads = append(downloads, selected[part.start:part.end]...)
		}
		if len(parts) == 0 {
			return fmt.Errorf("%s: %w", strings.Join(done, ", "), os.ErrExist)
		}
		for _, output := range done {
			fmt.Fprintf(d.Stdout, "merged\t%s\texists\n", output)
		}
	}
	// Created only now, so a run that finds every part merged leaves no
	// empty episode directory behind.
	if err := os.MkdirAll(episodeDir, 0o755); err != nil {
		return err
	}
	if err := cleanDownloadParts(episodeDir); err != nil {
		return err
	}
	if err := downloadEpisodes(ctx, d, rotation, downloads, f.jobs, f.quality, f.retryFor, time.Minute); err != nil {
		return err
	}
	for i, part := range parts {
		merged := files[part.start:part.end]
		concat := media.Concat
		if f.deleteEps {
			// The merged file becomes the only copy, so it is checked
			// against every episode before it is published. A part that a
			// later run finds on disk has therefore passed that check.
			concat = media.ConcatVerified
		}
		if err := concat(ctx, episodeDir, merged, part.output); err != nil {
			if errors.Is(err, media.ErrStreamMismatch) {
				for _, rest := range parts[i+1:] {
					if verr := media.ValidateEpisodes(ctx, episodeDir, files[rest.start:rest.end]); verr != nil {
						return verr
					}
				}
			}
			return err
		}
		fmt.Fprintf(d.Stdout, "merged\t%s\t%d episodes\n", part.output, len(merged))
		if !f.deleteEps {
			continue
		}
		fmt.Fprintf(d.Stdout, "verified\t%s\n", part.output)
		for _, target := range selected[part.start:part.end] {
			if err := os.Remove(target.path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("delete episode %s: %w", target.path, err)
			}
			fmt.Fprintf(d.Stdout, "%d\t%s\tdeleted\n", target.episode.Number, target.path)
		}
	}
	if episodeDir != dir {
		// Succeeds only once the directory is empty: it stays while
		// episodes are kept or a re-encode left its originals/ there.
		_ = os.Remove(episodeDir)
	}
	return nil
}

// mergeStem checks a --merge-name value and returns it without a trailing
// .mp4: the stem names both the merged file (stem.mp4) and the directory of
// its episodes (stem), so it must be a single file name, as a path belongs
// in --merge. Characters that safeFileName would replace are refused rather
// than rewritten, so the names on disk are exactly the ones asked for.
func mergeStem(name string) (string, error) {
	if ext := filepath.Ext(name); strings.EqualFold(ext, ".mp4") {
		name = strings.TrimSuffix(name, ext)
	}
	if safeFileName(name) != name || name == "" {
		return "", usage(`--merge-name needs a plain file name, without / \ : * ? " < > |, control characters, or leading or trailing spaces and dots`)
	}
	return name, nil
}

// mergeChunk is the most episodes merged into one file. A longer merge is
// split into several, about 1 GB each at Hongguo's usual bitrates.
var mergeChunk = 150

// mergePart is one merged file and the range of selected episodes it holds.
type mergePart struct {
	output     string
	start, end int
}

// mergeParts splits a merge of the numbered episodes into files of at most
// mergeChunk episodes. A merge that fits in one file keeps the requested
// name; otherwise each part is named after its episodes, as in
// 全集_第001-150集.mp4, which also tells an earlier run's parts apart.
func mergeParts(output string, numbers []int, width int) []mergePart {
	if len(numbers) <= mergeChunk {
		return []mergePart{{output, 0, len(numbers)}}
	}
	ext := filepath.Ext(output)
	stem := strings.TrimSuffix(output, ext)
	var parts []mergePart
	for start := 0; start < len(numbers); start += mergeChunk {
		end := min(start+mergeChunk, len(numbers))
		span := fmt.Sprintf("第%0*d-%0*d集", width, numbers[start], width, numbers[end-1])
		if end-start == 1 {
			span = fmt.Sprintf("第%0*d集", width, numbers[start])
		}
		parts = append(parts, mergePart{stem + "_" + span + ext, start, end})
	}
	return parts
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

func downloadEpisodeBatch(ctx context.Context, d Dependencies, rotation *deviceRotation, targets []episodeTarget, workers int, quality string) map[int]error {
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
				written, skipped, err := downloadEpisode(ctx, worker, rotation, target.episode, target.path, quality)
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

func downloadEpisodes(ctx context.Context, d Dependencies, rotation *deviceRotation, targets []episodeTarget, workers int, quality string, retryFor, initialDelay time.Duration) error {
	failures := downloadEpisodeBatch(ctx, d, rotation, targets, workers, quality)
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
			written, skipped, err := downloadEpisode(recovery, d, rotation, probe.episode, probe.path, quality)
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
			failures = downloadEpisodeBatch(ctx, d, rotation, pending, workers, quality)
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

type episodeChecker interface {
	CheckEpisode(ctx context.Context, path string, expected time.Duration) error
}

// existingChecker verifies an episode file already on disk (see
// media.Launcher.CheckExistingEpisode).
type existingChecker interface {
	CheckExistingEpisode(ctx context.Context, path string, expected time.Duration) error
}

// reusableEpisode reports whether path already holds the whole episode. A
// file that fails the check (empty, truncated, or shorter than the catalog)
// is removed so the episode is fetched again: new downloads are checked
// before they are published, but a file may also come from an older ohg,
// another program or a damaged disk, and no merge could use it.
func reusableEpisode(ctx context.Context, d Dependencies, episode model.Episode, path string) (bool, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("invalid existing episode file %s", path)
	}
	var bad error
	if info.Size() == 0 {
		bad = errors.New("empty file")
	} else if checker, ok := d.Media.(existingChecker); ok {
		bad = checker.CheckExistingEpisode(ctx, path, episode.Duration)
	}
	if bad == nil {
		return true, nil
	}
	// A cancelled check says nothing about the file.
	if err := ctx.Err(); err != nil {
		return false, err
	}
	fmt.Fprintf(d.Stderr, "ohg: episode %d: existing file %s is incomplete (%v); downloading it again\n", episode.Number, path, bad)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	return false, nil
}

// downloadEpisode saves one episode to path through a .part file, so path
// only ever holds a complete episode. An existing path that passes
// reusableEpisode is skipped.
func downloadEpisode(ctx context.Context, d Dependencies, rotation *deviceRotation, episode model.Episode, path, quality string) (written int64, skipped bool, err error) {
	if exists, err := reusableEpisode(ctx, d, episode, path); exists || err != nil {
		return 0, exists, err
	}
	if err := catalogEpisodeError(episode); err != nil {
		return 0, false, err
	}
	pb, err := rotation.resolvePlayback(ctx, d, episode)
	if err != nil && !(errors.Is(err, sdk.ErrDRMProtected) && pb != nil) {
		return 0, false, err
	}
	stream, err := pb.Select(quality)
	if err != nil {
		return 0, false, usage("%s", err.Error())
	}
	// The selected representation decides: a model may mix clear and
	// encrypted ones (Playback.Protected means any is encrypted).
	key := ""
	if stream.Protected {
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
		n, err := saveStream(ctx, d, stream.Codec, url, pb.AudioURL, key, stream.Protected, part, 0)
		if err != nil {
			return n, err
		}
		if n == 0 {
			// The backup writer needs a fresh destination after an empty CDN file.
			if err := os.Remove(part); err != nil && !errors.Is(err, os.ErrNotExist) {
				return 0, err
			}
			return 0, fmt.Errorf("episode %d download was empty", episode.Number)
		}
		if checker, ok := d.Media.(episodeChecker); ok && episode.Duration > 0 {
			if err := checker.CheckEpisode(ctx, part, episode.Duration); err != nil {
				if rmErr := os.Remove(part); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
					return 0, rmErr
				}
				return 0, err
			}
		}
		return n, nil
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
