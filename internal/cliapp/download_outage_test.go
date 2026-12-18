package cliapp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/beilunyang/openhongguo/sdk"
	"github.com/beilunyang/openhongguo/sdk/model"
)

// All outage tests use one worker so the order of playback requests is observable.
type outageCatalog struct {
	*detailCatalog
	failure  func(attempt int) error
	attempts []string
	times    []time.Time
}

func (s *outageCatalog) ResolvePlayback(_ context.Context, id string, _ sdk.PlaybackOptions) (*model.Playback, error) {
	s.attempts = append(s.attempts, id)
	s.times = append(s.times, time.Now())
	if err := s.failure(len(s.attempts)); err != nil {
		return nil, err
	}
	return &model.Playback{Streams: []model.Stream{{URL: id}}}, nil
}

type outageMedia struct{ fakeMedia }

func (m *outageMedia) Save(_ context.Context, id, path string) (int64, error) {
	return int64(len(id)), os.WriteFile(path, []byte(id), 0o600)
}

func outageTargets(dir string, episodes []model.Episode) []episodeTarget {
	var targets []episodeTarget
	for _, episode := range episodes {
		targets = append(targets, episodeTarget{episode, filepath.Join(dir, fmt.Sprintf("第%03d集.mp4", episode.Number))})
	}
	return targets
}

func TestDownloadRetryForRecoversAfterWholeBatchIsEmpty(t *testing.T) {
	svc := &outageCatalog{detailCatalog: newDetailCatalog(), failure: func(attempt int) error {
		// A complete first pass and two subsequent probes all see the same outage.
		if attempt <= 5 {
			return fmt.Errorf("empty response: %w", sdk.ErrAnonymousLimited)
		}
		return nil
	}}
	targets := outageTargets(t.TempDir(), svc.episodes)
	deps := Dependencies{Service: svc, Media: &outageMedia{}, Stdout: io.Discard, Stderr: io.Discard}
	const delay = 3 * time.Millisecond
	if err := downloadEpisodes(context.Background(), deps, nil, targets, 1, "", time.Second, delay); err != nil {
		t.Fatal(err)
	}
	a, b, c := svc.episodes[0].ID, svc.episodes[1].ID, svc.episodes[2].ID
	want := []string{a, b, c, a, b, c}
	if len(svc.attempts) != 8 || !slices.Equal(svc.attempts[:6], want) {
		t.Fatalf("expected initial pass, three rotating probes and two resumed downloads, got %v", svc.attempts)
	}
	for i, pause := range []time.Duration{delay, 2 * delay, 4 * delay} {
		if elapsed := svc.times[3+i].Sub(svc.times[2+i]); elapsed < pause {
			t.Fatalf("probe %d followed previous request after %v, want at least %v", i+1, elapsed, pause)
		}
	}
	for _, target := range targets {
		data, err := os.ReadFile(target.path)
		if err != nil || string(data) != target.episode.ID {
			t.Errorf("episode %d contents = %q, error = %v", target.episode.Number, data, err)
		}
	}
}

func TestDownloadRetryForExpiryPreservesCacheAndSkipsMerge(t *testing.T) {
	svc := &outageCatalog{detailCatalog: newDetailCatalog(), failure: func(int) error { return sdk.ErrAnonymousLimited }}
	dir := t.TempDir()
	cached := filepath.Join(dir, "第002集.mp4")
	if err := os.WriteFile(cached, []byte("cached episode"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	deps := Dependencies{Service: svc, Media: &outageMedia{}, Stderr: &stderr}
	const budget = 20 * time.Millisecond
	start := time.Now()
	code := Run(context.Background(), []string{"download", detailURL, "--dir", dir, "--jobs", "1", "--retry-for", budget.String()}, deps)
	if code != ExitUnavailable || !strings.Contains(stderr.String(), "2 of 3 episodes failed; missing episodes: 1,3:") {
		t.Fatalf("exit %d, stderr %s", code, &stderr)
	}
	if time.Since(start) < budget {
		t.Fatalf("returned before retry window %v elapsed", budget)
	}
	want := []string{svc.episodes[0].ID, svc.episodes[2].ID}
	if !slices.Equal(svc.attempts, want) {
		t.Fatalf("expected only uncached episodes %v before first probe was due, got %v", want, svc.attempts)
	}
	if data, err := os.ReadFile(cached); err != nil || string(data) != "cached episode" {
		t.Fatalf("cached episode = %q, error = %v", data, err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(cached) {
		t.Fatalf("expected only cached episode, got %v (%v)", entries, err)
	}
}

func TestDownloadRetryForStopsOnPermanentFailure(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		t.Run(fmt.Sprintf("mixed=%t", mixed), func(t *testing.T) {
			svc := &outageCatalog{detailCatalog: newDetailCatalog(), failure: func(attempt int) error {
				if mixed && attempt > 1 {
					return sdk.ErrAnonymousLimited
				}
				return sdk.ErrContentUnavailable
			}}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			var stderr bytes.Buffer
			deps := Dependencies{Service: svc, Media: &outageMedia{}, Stderr: &stderr}
			code := Run(ctx, []string{"download", detailURL, "--dir", t.TempDir(), "--jobs", "1", "--retry-for=1h"}, deps)
			if code != ExitFailure || ctx.Err() != nil || len(svc.attempts) != 3 || !strings.Contains(stderr.String(), "missing episodes: 1-3") {
				t.Fatalf("exit %d, ctx %v, attempts %v, stderr %s", code, ctx.Err(), svc.attempts, &stderr)
			}
		})
	}
}

func TestDownloadRetryForCancellationInterruptsBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc := &outageCatalog{detailCatalog: newDetailCatalog(), failure: func(attempt int) error {
		if attempt == 3 {
			time.AfterFunc(20*time.Millisecond, cancel)
		}
		return sdk.ErrAnonymousLimited
	}}
	targets := outageTargets(t.TempDir(), svc.episodes)
	deps := Dependencies{Service: svc, Media: &outageMedia{}, Stdout: io.Discard, Stderr: io.Discard}
	done := make(chan error, 1)
	go func() { done <- downloadEpisodes(ctx, deps, nil, targets, 1, "", time.Hour, time.Minute) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || len(svc.attempts) != 3 {
			t.Fatalf("result %v, attempts %v", err, svc.attempts)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancellation failed to interrupt a minute-long backoff")
	}
}

func TestDownloadRetryForFlag(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want time.Duration
	}{{nil, 0}, {[]string{"--retry-for=0"}, 0}, {[]string{"--retry-for", "1m30s"}, 90 * time.Second}} {
		f, err := parseFlags(tc.args)
		if err != nil || f.retryFor != tc.want {
			t.Errorf("parseFlags(%v): duration %v, error %v", tc.args, f.retryFor, err)
		}
	}
	for _, arg := range []string{"--retry-for=-1s", "--retry-for=5", "--retry-for=later", "--retry-for"} {
		if _, err := parseFlags([]string{arg}); !errors.Is(err, errUsage) {
			t.Errorf("parseFlags(%q): expected usage error, got %v", arg, err)
		}
	}
}
