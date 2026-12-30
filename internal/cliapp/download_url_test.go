package cliapp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/beilunyang/openhongguo/internal/media"
	"github.com/beilunyang/openhongguo/sdk"
	"github.com/beilunyang/openhongguo/sdk/model"
)

const detailID = "7695341442876574744"
const detailURL = "https://hongguoduanju.com/detail?series_id=" + detailID

func TestDownloadDetailURL(t *testing.T) {
	for _, raw := range []string{detailURL, "https://WWW.hongguoduanju.com/detail/?share=1&series_id=" + detailID + "#top"} {
		if id, err := detailURLID(raw); err != nil || id != detailID {
			t.Fatalf("detailURLID(%q) = %q, %v", raw, id, err)
		}
	}
	for _, raw := range []string{
		"https://example.org/detail?series_id=1234",
		"https://hongguoduanju.com/play?series_id=1234",
		"https://hongguoduanju.com/detail?share=1",
		detailURL + "&series_id=1234",
		"https://hongguoduanju.com/detail?series_id=invalid",
	} {
		svc := &seqService{}
		deps := Dependencies{Service: svc, Media: &fakeMedia{}, Stdout: io.Discard, Stderr: io.Discard}
		if code := Run(context.Background(), []string{"download", raw}, deps); code != ExitUsage || svc.query != "" {
			t.Fatalf("%q: exit %d, search query %q", raw, code, svc.query)
		}
	}
}

type detailCatalog struct {
	playService
}

type intermittentCatalog struct {
	*detailCatalog
	attempts []string
}

func (s *intermittentCatalog) ResolvePlayback(ctx context.Context, id string, opts sdk.PlaybackOptions) (*model.Playback, error) {
	s.attempts = append(s.attempts, id)
	if len(s.attempts) == 1 {
		return nil, fmt.Errorf("empty playback: %w", sdk.ErrAnonymousLimited)
	}
	return s.detailCatalog.ResolvePlayback(ctx, id, opts)
}

func (s *detailCatalog) GetSeries(_ context.Context, id string) (*model.Series, error) {
	if id != detailID {
		return nil, fmt.Errorf("unexpected series ID %q", id)
	}
	return &model.Series{SeriesSummary: model.SeriesSummary{ID: id, Title: "Fixture", EpisodeCount: 3}, Platform: model.PlatformOuter}, nil
}

func newDetailCatalog() *detailCatalog {
	eps := threeEpisodes()
	for i := range eps {
		eps[i].Playable = true
	}
	return &detailCatalog{playService{episodes: eps}}
}

func TestDownloadDetailURLRefusesIncompleteCatalog(t *testing.T) {
	for _, mode := range []string{"missing", "unplayable"} {
		t.Run(mode, func(t *testing.T) {
			svc := newDetailCatalog()
			if mode == "missing" {
				svc.episodes = svc.episodes[:2]
			} else {
				svc.episodes[1].Playable = false
			}
			dir := t.TempDir()
			deps := Dependencies{Service: svc, Media: &fakeMedia{}, Stdout: io.Discard, Stderr: io.Discard}
			if code := Run(context.Background(), []string{"download", detailURL, "--dir", dir}, deps); code != ExitFailure {
				t.Fatalf("exit %d", code)
			}
			if _, err := os.Stat(filepath.Join(dir, "全集.mp4")); !errors.Is(err, os.ErrNotExist) || svc.episodeID != "" {
				t.Fatalf("merged file stat: %v, playback requested for %q", err, svc.episodeID)
			}
		})
	}
}

func makeDownloadTestClip(t *testing.T, videoSeconds, audioSeconds int) string {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not installed")
	}
	clip := filepath.Join(t.TempDir(), "clip.mp4")
	cmd := exec.Command("ffmpeg", "-nostdin", "-v", "error",
		"-f", "lavfi", "-i", fmt.Sprintf("color=s=32x32:r=2:d=%d", videoSeconds),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=d=%d", audioSeconds), "-c:v", "mpeg4", "-c:a", "aac", clip)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create fixture: %v, %s", err, output)
	}
	return clip
}

func TestDownloadEmptyMediaTriesBackup(t *testing.T) {
	clip := makeDownloadTestClip(t, 1, 1)
	want, err := os.ReadFile(clip)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/valid.mp4" {
			http.ServeFile(w, r, clip)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	for _, tc := range []struct {
		backup string
		exit   int
	}{{"/valid.mp4", ExitOK}, {"/also-empty.mp4", ExitFailure}} {
		t.Run(strings.TrimPrefix(tc.backup, "/"), func(t *testing.T) {
			svc := newDetailCatalog()
			svc.playback = &model.Playback{Streams: []model.Stream{{URL: server.URL + "/empty.mp4", BackupURL: server.URL + tc.backup}}}
			var stderr bytes.Buffer
			deps := Dependencies{Service: svc, Media: media.New(), Stderr: &stderr}
			dir := t.TempDir()
			code := Run(context.Background(), []string{"download", detailURL, "--episodes", "1", "--dir", dir}, deps)
			if code != tc.exit || !strings.Contains(stderr.String(), "retrying the backup URL") {
				t.Fatalf("exit %d, stderr %s", code, &stderr)
			}
			if tc.exit == ExitOK {
				got, err := os.ReadFile(filepath.Join(dir, "第001集.mp4"))
				if err != nil || !bytes.Equal(got, want) {
					t.Fatalf("saved %d bytes, want %d from backup: %v", len(got), len(want), err)
				}
			} else if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
				t.Fatalf("files after empty backup: %v, %v", entries, err)
			}
		})
	}
}

func TestDownloadFullSeriesMerges(t *testing.T) {
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe is not installed")
	}
	clip := makeDownloadTestClip(t, 1, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.ServeFile(w, r, clip) }))
	defer server.Close()

	// A bare ID must merge like a detail URL: both name the same series.
	// --merge-name places the file in the download directory, adding .mp4,
	// and keeps the episodes in a directory of the same name.
	for _, tc := range []struct {
		name, input, selection, mergeName, output string
		count                                     int
	}{
		{"full series after playback recovers", detailURL, "", "", "全集.mp4", 3},
		{"full series by ID", detailID, "", "", "全集.mp4", 3},
		{"full series named", detailID, "", "第7季", "第7季.mp4", 3},
		{"selection", detailURL, "3,1", "", "selected.mp4", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := newDetailCatalog()
			svc.playback = &model.Playback{Streams: []model.Stream{{URL: server.URL + "/clip.mp4"}}}
			var out, stderr bytes.Buffer
			deps := Dependencies{Service: svc, Media: media.New(), Stdout: &out, Stderr: &stderr}
			intermittent := &intermittentCatalog{detailCatalog: svc}
			if tc.selection == "" {
				deps.Service = intermittent
			}
			dir := t.TempDir()
			output := filepath.Join(dir, tc.output)
			args := []string{"download", tc.input, "--dir", dir, "--jobs", "1"}
			if tc.selection != "" {
				args = append(args, "--episodes", tc.selection, "--merge", output)
			}
			if tc.mergeName != "" {
				args = append(args, "--merge-name", tc.mergeName)
			}
			if code := Run(context.Background(), args, deps); code != ExitOK {
				t.Fatalf("exit %d: %s", code, &stderr)
			}
			if info, err := os.Stat(output); err != nil || info.Size() == 0 || !strings.Contains(out.String(), fmt.Sprintf("merged\t%s\t%d episodes", output, tc.count)) {
				t.Fatalf("output %q: %v, stdout: %s", output, err, &out)
			}
			if tc.selection == "" {
				a, b, c := svc.episodes[0].ID, svc.episodes[1].ID, svc.episodes[2].ID
				if !slices.Equal(intermittent.attempts, []string{a, b, a, c}) {
					t.Fatalf("expected episode 1 to be recovered after 2, got %v", intermittent.attempts)
				}
			}
			if tc.selection != "" {
				if _, err := os.Stat(filepath.Join(dir, "第002集.mp4")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unselected episode stat: %v", err)
				}
			}
			if tc.mergeName != "" {
				if _, err := os.Stat(filepath.Join(dir, "全集.mp4")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("default merged file stat: %v", err)
				}
				if _, err := os.Stat(filepath.Join(dir, tc.mergeName, "第001集.mp4")); err != nil {
					t.Fatalf("episode in the named directory: %v", err)
				}
				if _, err := os.Stat(filepath.Join(dir, "第001集.mp4")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("episode in the download directory: %v", err)
				}
			}
		})
	}
}

// Seasons downloaded into one --dir under different --merge-name values
// must not reuse each other's files: another season's leftover episodes and
// merged file stay untouched, and each season's episode directory goes away
// once its episodes are merged and deleted, unless a re-encode left
// originals/ in it.
func TestDownloadNamedMergesShareDir(t *testing.T) {
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe is not installed")
	}
	clip := makeDownloadTestClip(t, 1, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.ServeFile(w, r, clip) }))
	defer server.Close()

	dir := t.TempDir()
	stale := map[string]string{
		"第001集.mp4":               "an earlier season's episode",
		"第6季.mp4":                 "an earlier season's merge",
		"第8季/originals/第001集.mp4": "originals left by a re-encode",
	}
	for name, data := range stale {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run := func(name string) (int, string) {
		svc := newDetailCatalog()
		svc.playback = &model.Playback{Streams: []model.Stream{{URL: server.URL + "/clip.mp4"}}}
		var stderr bytes.Buffer
		deps := Dependencies{Service: svc, Media: media.New(), Stdout: io.Discard, Stderr: &stderr}
		code := Run(context.Background(), []string{"download", detailURL, "--dir", dir, "--jobs", "1", "--delete-episodes", "--merge-name", name}, deps)
		return code, stderr.String()
	}

	for _, name := range []string{"第7季", "第8季"} {
		if code, stderr := run(name); code != ExitOK {
			t.Fatalf("%s: exit %d: %s", name, code, stderr)
		}
		if info, err := os.Stat(filepath.Join(dir, name+".mp4")); err != nil || info.Size() == 0 {
			t.Fatalf("%s.mp4: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "第7季")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("emptied episode directory left: %v", err)
	}
	if names, _ := filepath.Glob(filepath.Join(dir, "第8季", "第*集.mp4")); len(names) != 0 {
		t.Fatalf("episodes left: %q", names)
	}
	for name, data := range stale {
		if got, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name))); err != nil || string(got) != data {
			t.Fatalf("%s changed: %q, %v", name, got, err)
		}
	}
	// Finished: a rerun stops without recreating the episode directory.
	if code, stderr := run("第7季"); code != ExitFailure || !strings.Contains(stderr, "file already exists") {
		t.Fatalf("rerun: exit %d: %s", code, stderr)
	}
	if _, err := os.Stat(filepath.Join(dir, "第7季")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rerun recreated the episode directory: %v", err)
	}
}

func TestMergeStem(t *testing.T) {
	for in, want := range map[string]string{"第7季": "第7季", "第7季.mp4": "第7季", "S7.MP4": "S7", "v1.5": "v1.5"} {
		if got, err := mergeStem(in); err != nil || got != want {
			t.Fatalf("mergeStem(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", ".", "..", ".mp4", "x..mp4", "a/b", `a\b`, "a:b", " 第7季", "第7季.", "a\tb"} {
		if got, err := mergeStem(in); err == nil {
			t.Fatalf("mergeStem(%q) = %q, want an error", in, got)
		}
	}
}

type recordingCatalog struct {
	*detailCatalog
	mu       sync.Mutex
	resolved []string
}

func (s *recordingCatalog) ResolvePlayback(ctx context.Context, id string, opts sdk.PlaybackOptions) (*model.Playback, error) {
	s.mu.Lock()
	s.resolved = append(s.resolved, id)
	s.mu.Unlock()
	return s.detailCatalog.ResolvePlayback(ctx, id, opts)
}

// Long merges are split into parts; --delete-episodes removes each part's
// episodes once the part is verified, and a later run skips finished parts
// instead of fetching their episodes again.
func TestDownloadSplitsMergeAndDeletesEpisodes(t *testing.T) {
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe is not installed")
	}
	defer func(chunk int) { mergeChunk = chunk }(mergeChunk)
	mergeChunk = 2
	clip := makeDownloadTestClip(t, 1, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.ServeFile(w, r, clip) }))
	defer server.Close()

	dir := t.TempDir()
	first, second := filepath.Join(dir, "全集_第001-002集.mp4"), filepath.Join(dir, "全集_第003集.mp4")
	run := func() (*recordingCatalog, int, string, string) {
		svc := &recordingCatalog{detailCatalog: newDetailCatalog()}
		svc.playback = &model.Playback{Streams: []model.Stream{{URL: server.URL + "/clip.mp4"}}}
		var out, stderr bytes.Buffer
		deps := Dependencies{Service: svc, Media: media.New(), Stdout: &out, Stderr: &stderr}
		code := Run(context.Background(), []string{"download", detailURL, "--dir", dir, "--jobs", "1", "--delete-episodes"}, deps)
		return svc, code, out.String(), stderr.String()
	}

	svc, code, out, stderr := run()
	if code != ExitOK {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	for _, line := range []string{
		"merged\t" + first + "\t2 episodes\n", "verified\t" + first + "\n",
		"merged\t" + second + "\t1 episodes\n", "verified\t" + second + "\n",
		"3\t" + filepath.Join(dir, "第003集.mp4") + "\tdeleted\n",
	} {
		if !strings.Contains(out, line) {
			t.Fatalf("stdout lacks %q:\n%s", line, out)
		}
	}
	if names, _ := filepath.Glob(filepath.Join(dir, "第*集.mp4")); len(names) != 0 || len(svc.resolved) != 3 {
		t.Fatalf("episodes left %q, resolved %v", names, svc.resolved)
	}
	if _, err := os.Stat(filepath.Join(dir, "全集.mp4")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unsplit merge: %v", err)
	}
	kept, err := os.ReadFile(first)
	if err != nil {
		t.Fatal(err)
	}

	// Everything merged: nothing is fetched again.
	if svc, code, out, stderr := run(); code != ExitFailure || !strings.Contains(stderr, "file already exists") || len(svc.resolved) != 0 ||
		out != "merged\t"+first+"\texists\nmerged\t"+second+"\texists\n" {
		t.Fatalf("rerun: exit %d, resolved %v, stdout %s, stderr %s", code, svc.resolved, out, stderr)
	}
	// A run that stopped before the second part resumes with it alone.
	if err := os.Remove(second); err != nil {
		t.Fatal(err)
	}
	svc, code, out, stderr = run()
	if code != ExitOK || !strings.Contains(out, "merged\t"+first+"\texists\n") || !strings.Contains(out, "verified\t"+second+"\n") {
		t.Fatalf("resume: exit %d, stdout %s, stderr %s", code, out, stderr)
	}
	if len(svc.resolved) != 1 || svc.resolved[0] != svc.episodes[2].ID {
		t.Fatalf("resume fetched %v, want episode 3 only", svc.resolved)
	}
	if data, err := os.ReadFile(first); err != nil || !bytes.Equal(data, kept) {
		t.Fatalf("finished part changed: %v", err)
	}
}

func TestDownloadMergeFlagsConflict(t *testing.T) {
	svc := newDetailCatalog()
	deps := Dependencies{Service: svc, Media: &fakeMedia{}, Stdout: io.Discard, Stderr: io.Discard}
	args := []string{"download", detailID, "--merge", "x.mp4", "--no-merge", "--dir", t.TempDir()}
	if code := Run(context.Background(), args, deps); code != ExitUsage || svc.episodeID != "" {
		t.Fatalf("exit %d, playback requested for %q", code, svc.episodeID)
	}
	// A title is not searched for, nor a pick asked for, first.
	titles := &seqService{playService: playService{episodes: threeEpisodes()}}
	deps.Service = titles
	args = []string{"download", "剧名", "--pick", "--merge", "x.mp4", "--no-merge"}
	if code := Run(context.Background(), args, deps); code != ExitUsage || titles.query != "" {
		t.Fatalf("exit %d, searched for %q", code, titles.query)
	}
	for _, extra := range [][]string{
		{"--merge-name", "x", "--merge", "x.mp4"},
		{"--merge-name", "x", "--no-merge"},
		{"--merge-name", "sub/x"},
	} {
		args = append([]string{"download", "剧名", "--pick"}, extra...)
		if code := Run(context.Background(), args, deps); code != ExitUsage || titles.query != "" {
			t.Fatalf("%q: exit %d, searched for %q", extra, code, titles.query)
		}
	}
}

func TestDownloadDetailURLRejectsCachedPreview(t *testing.T) {
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe is not installed")
	}
	dir := t.TempDir()
	full := makeDownloadTestClip(t, 4, 4)
	preview := makeDownloadTestClip(t, 1, 4)
	original, err := os.ReadFile(preview)
	if err != nil {
		t.Fatal(err)
	}
	svc := newDetailCatalog()
	for i, clip := range []string{full, preview, full} {
		svc.episodes[i].Duration = 4 * time.Second
		data, err := os.ReadFile(clip)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("第%03d集.mp4", i+1)), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	var stderr bytes.Buffer
	deps := Dependencies{Service: svc, Media: &fakeMedia{}, Stderr: &stderr}
	code := Run(context.Background(), []string{"download", detailURL, "--dir", dir}, deps)
	if code != ExitFailure || !strings.Contains(stderr.String(), "第002集.mp4: video duration 1s, shorter than catalog duration 4s") {
		t.Fatalf("exit %d, stderr %s", code, &stderr)
	}
	if _, err := os.Stat(filepath.Join(dir, "全集.mp4")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("merged file stat: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "第002集.mp4")); err != nil || !bytes.Equal(data, original) {
		t.Fatalf("cached input changed: %v", err)
	}
}

func TestDownloadShortMediaTriesBackupAndRejectsTruncated(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	shortClip := makeDownloadTestClip(t, 1, 1)
	fullClip := makeDownloadTestClip(t, 4, 4)
	fullBytes, err := os.ReadFile(fullClip)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/short.mp4", "/short-backup.mp4":
			http.ServeFile(w, r, shortClip)
		case "/full.mp4":
			http.ServeFile(w, r, fullClip)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	for _, tc := range []struct {
		name   string
		backup string
		exit   int
	}{
		{"backup recovers", "/full.mp4", ExitOK},
		{"both short", "/short-backup.mp4", ExitFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := newDetailCatalog()
			svc.episodes[0].Duration = 4 * time.Second
			svc.playback = &model.Playback{Streams: []model.Stream{{
				URL:       server.URL + "/short.mp4",
				BackupURL: server.URL + tc.backup,
			}}}
			var stderr bytes.Buffer
			deps := Dependencies{Service: svc, Media: media.New(), Stdout: io.Discard, Stderr: &stderr}
			dir := t.TempDir()
			code := Run(context.Background(), []string{"download", detailURL, "--episodes", "1", "--no-merge", "--dir", dir}, deps)
			if code != tc.exit {
				t.Fatalf("exit %d, want %d, stderr: %s", code, tc.exit, &stderr)
			}
			if !strings.Contains(stderr.String(), "video duration 1s, shorter than catalog duration 4s; retrying the backup URL") {
				t.Fatalf("missing backup retry after short primary: %s", &stderr)
			}
			if tc.exit == ExitOK {
				got, err := os.ReadFile(filepath.Join(dir, "第001集.mp4"))
				if err != nil || !bytes.Equal(got, fullBytes) {
					t.Fatalf("saved %d bytes, want %d from full backup: %v", len(got), len(fullBytes), err)
				}
			} else if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
				t.Fatalf("expected no published or temp files after short backup, got %v (%v)", entries, err)
			}
		})
	}
}

func TestDownloadMultiPartChecksLaterPartsBeforeStreamMismatch(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	defer func(chunk int) { mergeChunk = chunk }(mergeChunk)
	mergeChunk = 2

	dir := t.TempDir()
	makeClip := func(name, size string, seconds int) {
		t.Helper()
		cmd := exec.Command("ffmpeg", "-nostdin", "-v", "error",
			"-f", "lavfi", "-i", fmt.Sprintf("color=s=%s:r=2:d=%d", size, seconds),
			"-f", "lavfi", "-i", fmt.Sprintf("sine=d=%d", seconds),
			"-c:v", "mpeg4", "-c:a", "aac", filepath.Join(dir, name))
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("create %s: %v, %s", name, err, output)
		}
	}
	makeClip("第001集.mp4", "32x32", 4)
	makeClip("第002集.mp4", "64x64", 4)
	makeClip("第003集.mp4", "32x32", 1)

	svc := newDetailCatalog()
	for i := range svc.episodes {
		svc.episodes[i].Duration = 4 * time.Second
	}
	var stderr bytes.Buffer
	deps := Dependencies{Service: svc, Media: &fakeMedia{}, Stdout: io.Discard, Stderr: &stderr}
	code := Run(context.Background(), []string{"download", detailURL, "--dir", dir}, deps)
	if code != ExitFailure {
		t.Fatalf("exit %d, stderr %s", code, &stderr)
	}
	if !strings.Contains(stderr.String(), "第003集.mp4: video duration 1s, shorter than catalog duration 4s") {
		t.Fatalf("expected part 2 truncated error, stderr %s", &stderr)
	}
	if strings.Contains(stderr.String(), "cannot stream-copy") {
		t.Fatalf("reported stream mismatch before checking part 2 durations: %s", &stderr)
	}
}
