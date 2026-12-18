package cliapp

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/beilunyang/openhongguo/sdk"
	"github.com/beilunyang/openhongguo/sdk/model"
)

func TestDownloadSelectionKeepsPlayableCatalogEntries(t *testing.T) {
	for _, input := range []string{detailURL, detailID} {
		t.Run(input, func(t *testing.T) {
			svc := newDetailCatalog()
			svc.episodes = svc.episodes[1:]
			svc.episodes[0].Playable = false
			svc.playback = &model.Playback{Streams: []model.Stream{{URL: "fixture"}}}
			dir := t.TempDir()
			var stderr bytes.Buffer
			deps := Dependencies{Service: svc, Media: &outageMedia{}, Stdout: io.Discard, Stderr: &stderr}
			args := []string{"download", input, "--episodes", "1-3", "--dir", dir}
			if code := Run(context.Background(), args, deps); code != ExitFailure {
				t.Fatalf("exit %d: %s", code, &stderr)
			}
			for _, msg := range []string{"1 is missing from the catalog", "2 is unavailable for playback", "2 of 3 episodes failed; missing episodes: 1-2"} {
				if !strings.Contains(stderr.String(), msg) {
					t.Errorf("missing %q in %q", msg, &stderr)
				}
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 1 || entries[0].Name() != "第003集.mp4" || svc.episodeID != svc.episodes[1].ID {
				t.Fatalf("outputs %v, error %v, resolved episode %q", entries, err, svc.episodeID)
			}
		})
	}
}

func TestDownloadCatalogGapStopsOutageWait(t *testing.T) {
	svc := &outageCatalog{detailCatalog: newDetailCatalog(), failure: func(int) error { return sdk.ErrAnonymousLimited }}
	svc.episodes = svc.episodes[1:]
	var stderr bytes.Buffer
	deps := Dependencies{Service: svc, Media: &outageMedia{}, Stdout: io.Discard, Stderr: &stderr}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	args := []string{"download", detailID, "--episodes", "1-3", "--dir", t.TempDir(), "--jobs", "1", "--retry-for", "1h"}
	if code := Run(ctx, args, deps); code != ExitFailure || ctx.Err() != nil {
		t.Fatalf("exit %d, context %v, stderr %q", code, ctx.Err(), &stderr)
	}
	if len(svc.attempts) != 2 || strings.Contains(stderr.String(), "waiting for playback") || !strings.Contains(stderr.String(), "missing episodes: 1-3") {
		t.Fatalf("attempts %v, stderr %q", svc.attempts, &stderr)
	}
}

type pausedDownloadMedia struct {
	fakeMedia
	content string
	ready   chan struct{}
	resume  chan struct{}
}

func (m *pausedDownloadMedia) Save(ctx context.Context, _, path string) (int64, error) {
	if err := os.WriteFile(path, []byte(m.content), 0o600); err != nil {
		return 0, err
	}
	close(m.ready)
	select {
	case <-m.resume:
		return int64(len(m.content)), nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func TestDownloadConcurrentPublicationPreservesWinner(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "第001集.mp4")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		skipped bool
		err     error
	}
	start := func(content string) (*pausedDownloadMedia, chan result) {
		svc := newDetailCatalog()
		svc.playback = &model.Playback{Streams: []model.Stream{{URL: "fixture"}}}
		m := &pausedDownloadMedia{content: content, ready: make(chan struct{}), resume: make(chan struct{})}
		deps := Dependencies{Service: svc, Media: m, Stdout: io.Discard, Stderr: io.Discard}
		done := make(chan result, 1)
		go func() {
			_, skipped, err := downloadEpisode(ctx, deps, nil, svc.episodes[0], path, "")
			done <- result{skipped, err}
		}()
		select {
		case <-m.ready:
		case res := <-done:
			t.Fatalf("download stopped before publication: %+v", res)
		}
		return m, done
	}
	first, firstDone := start("winner")
	second, secondDone := start("late publisher")
	close(first.resume)
	if res := <-firstDone; res.err != nil || res.skipped {
		t.Fatalf("first result %+v", res)
	}
	close(second.resume)
	if res := <-secondDone; res.err != nil || !res.skipped {
		t.Fatalf("second result %+v", res)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "winner" {
		t.Fatalf("published %q, error %v", data, err)
	}
}

func TestDownloadCleansInterruptedStage(t *testing.T) {
	const childDir = "OHG_TEST_INTERRUPTED_STAGE"
	if dir := os.Getenv(childDir); dir != "" {
		part, cleanup, err := newDownloadPart(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		if err := os.WriteFile(part, []byte("unfinished"), 0o600); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(os.Stdout, part)
		io.Copy(io.Discard, os.Stdin)
		return
	}
	dir := t.TempDir()
	child := exec.Command(os.Args[0], "-test.run=^TestDownloadCleansInterruptedStage$")
	child.Env = append(os.Environ(), childDir+"="+dir)
	in, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	child.Stderr = os.Stderr
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	// Unblock the child if a check fails before we simulate the abrupt exit.
	defer func() {
		if child.ProcessState == nil {
			child.Process.Kill()
			child.Wait()
		}
	}()
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	part := strings.TrimSpace(line)
	if _, err := os.Stat(filepath.Join(filepath.Dir(part), "owner.lock")); errors.Is(err, os.ErrNotExist) {
		t.Skip("file locking unavailable")
	}
	if err := cleanDownloadParts(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(part); err != nil {
		t.Fatalf("active part removed: %v", err)
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := child.Wait(); err == nil {
		t.Fatal("expected termination before deferred cleanup")
	}
	svc := newDetailCatalog()
	svc.playback = &model.Playback{Streams: []model.Stream{{URL: "fixture"}}}
	deps := Dependencies{Service: svc, Media: &outageMedia{}, Stdout: io.Discard, Stderr: io.Discard}
	args := []string{"download", detailID, "--episodes", "1", "--dir", dir}
	if code := Run(context.Background(), args, deps); code != ExitOK {
		t.Fatalf("retry exit %d", code)
	}
	if _, err := os.Stat(filepath.Dir(part)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("interrupted stage remains: %v", err)
	}
}
