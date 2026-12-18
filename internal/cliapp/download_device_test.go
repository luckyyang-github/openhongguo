package cliapp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/beilunyang/openhongguo/sdk"
	"github.com/beilunyang/openhongguo/sdk/model"
)

// The shipped client must keep satisfying deviceResetter, or downloads
// silently stop replacing the device.
var _ deviceResetter = (*sdk.Client)(nil)

// quotaService resolves quota episodes per anonymous device and then answers
// empty until ResetDevice registers a new device, as playback does since
// 2026-12. A negative quota answers every device empty, as in an outage.
type quotaService struct {
	*detailCatalog
	mu       sync.Mutex
	quota    int
	used     int
	resets   int
	resetErr error
}

func (s *quotaService) ResolvePlayback(_ context.Context, id string, _ sdk.PlaybackOptions) (*model.Playback, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.quota < 0 || s.used >= s.quota {
		return nil, fmt.Errorf("empty response: %w", sdk.ErrAnonymousLimited)
	}
	s.used++
	return &model.Playback{Streams: []model.Stream{{URL: id}}}, nil
}

func (s *quotaService) ResetDevice(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resets++
	if s.resetErr != nil {
		return s.resetErr
	}
	s.used = 0
	return nil
}

// diskProfiles is a profile store that has a device on disk, or none.
type diskProfiles bool

func (p diskProfiles) Load(context.Context) (*sdk.DeviceProfile, error) {
	if !p {
		return nil, sdk.ErrProfileNotFound
	}
	return &sdk.DeviceProfile{}, nil
}

func (diskProfiles) Reset(context.Context) error { return nil }

func manyEpisodes(n int) []model.Episode {
	eps := make([]model.Episode, n)
	for i := range eps {
		eps[i] = model.Episode{ID: fmt.Sprintf("71000000000020%02d", i+1), Number: i + 1, Playable: true}
	}
	return eps
}

// rotationRun downloads n episodes with jobs workers and up to limit device
// replacements, and returns the error, the targets and what went to stderr.
func rotationRun(t *testing.T, svc *quotaService, onDisk bool, n, jobs, limit int) (error, []episodeTarget, string) {
	t.Helper()
	var stderr bytes.Buffer
	deps := Dependencies{Service: svc, Profiles: diskProfiles(onDisk), Media: &outageMedia{}, Stdout: io.Discard, Stderr: &stderr}
	targets := outageTargets(t.TempDir(), manyEpisodes(n))
	rotation := newDeviceRotation(context.Background(), deps, limit)
	err := downloadEpisodes(context.Background(), deps, rotation, targets, jobs, "", 0, time.Millisecond)
	return err, targets, stderr.String()
}

func savedEpisodes(targets []episodeTarget) int {
	n := 0
	for _, target := range targets {
		if _, err := os.Stat(target.path); err == nil {
			n++
		}
	}
	return n
}

func TestDownloadReplacesUsedUpDevice(t *testing.T) {
	svc := &quotaService{detailCatalog: newDetailCatalog(), quota: 4}
	// Three workers race onto each exhausted device; each one is replaced once.
	err, targets, stderr := rotationRun(t, svc, true, 10, 3, defaultDeviceResets)
	if err != nil {
		t.Fatalf("download failed: %v\n%s", err, stderr)
	}
	if got := savedEpisodes(targets); got != 10 {
		t.Fatalf("saved %d of 10 episodes\n%s", got, stderr)
	}
	// 4 + 4 + 2 episodes need two replacements.
	if svc.resets != 2 || strings.Count(stderr, "after 4 episodes this run; registered a new one") != 2 {
		t.Fatalf("resets = %d, stderr:\n%s", svc.resets, stderr)
	}
	if strings.Contains(stderr, "anonymous response") || strings.Contains(stderr, "empty response") {
		t.Fatalf("an episode reported the empty answer although a new device resolved it:\n%s", stderr)
	}
}

func TestDownloadKeepsNewDeviceWhenPlaybackIsDown(t *testing.T) {
	for _, tc := range []struct {
		name       string
		onDisk     bool
		wantResets int
	}{
		// An earlier run may have used up the device on disk: replace it once.
		{"device on disk", true, 1},
		// The run registers the first device itself: never replace it unproven.
		{"no device on disk", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &quotaService{detailCatalog: newDetailCatalog(), quota: -1}
			err, _, stderr := rotationRun(t, svc, tc.onDisk, 5, 2, defaultDeviceResets)
			if !errors.Is(err, sdk.ErrAnonymousLimited) {
				t.Fatalf("error = %v, want ErrAnonymousLimited", err)
			}
			if svc.resets != tc.wantResets {
				t.Fatalf("resets = %d, want %d\n%s", svc.resets, tc.wantResets, stderr)
			}
			if strings.Count(stderr, "playback looks down for every device") != 1 {
				t.Fatalf("want the reason reported once, stderr:\n%s", stderr)
			}
		})
	}
}

func TestDownloadDeviceResetsLimit(t *testing.T) {
	svc := &quotaService{detailCatalog: newDetailCatalog(), quota: 1}
	err, targets, stderr := rotationRun(t, svc, true, 4, 1, 1)
	if !errors.Is(err, sdk.ErrAnonymousLimited) || !strings.Contains(err.Error(), "missing episodes: 3-4") {
		t.Fatalf("error = %v\n%s", err, stderr)
	}
	if svc.resets != 1 || savedEpisodes(targets) != 2 || strings.Count(stderr, "allows no more devices") != 1 {
		t.Fatalf("resets = %d, saved %d, stderr:\n%s", svc.resets, savedEpisodes(targets), stderr)
	}

	svc = &quotaService{detailCatalog: newDetailCatalog(), quota: 1}
	if _, targets, _ := rotationRun(t, svc, true, 3, 1, 0); svc.resets != 0 || savedEpisodes(targets) != 1 {
		t.Fatalf("--device-resets 0: resets = %d, saved %d", svc.resets, savedEpisodes(targets))
	}
}

func TestDownloadStopsReplacingWhenRegistrationFails(t *testing.T) {
	svc := &quotaService{detailCatalog: newDetailCatalog(), quota: 1, resetErr: errors.New("register: HTTP 500")}
	err, targets, stderr := rotationRun(t, svc, true, 4, 1, defaultDeviceResets)
	if !errors.Is(err, sdk.ErrAnonymousLimited) || savedEpisodes(targets) != 1 {
		t.Fatalf("error = %v, saved %d\n%s", err, savedEpisodes(targets), stderr)
	}
	// The cleared store registers a device lazily; it is as unproven as any.
	if svc.resets != 1 || !strings.Contains(stderr, "registering a new anonymous device failed: register: HTTP 500") {
		t.Fatalf("resets = %d, stderr:\n%s", svc.resets, stderr)
	}
}

func TestDownloadCommandReplacesDevices(t *testing.T) {
	for _, tc := range []struct {
		args      []string
		wantCode  int
		wantSaved int
	}{
		{nil, ExitOK, 3},
		{[]string{"--device-resets", "0"}, ExitUnavailable, 1},
		{[]string{"--device-resets=1"}, ExitUnavailable, 2},
		{[]string{"--device-resets", "-1"}, ExitUsage, 0},
	} {
		svc := &quotaService{detailCatalog: newDetailCatalog(), quota: 1}
		dir := t.TempDir()
		var stderr bytes.Buffer
		deps := Dependencies{Service: svc, Profiles: diskProfiles(true), Media: &outageMedia{}, Stdout: io.Discard, Stderr: &stderr}
		args := append([]string{"download", detailID, "--no-merge", "--dir", dir, "--jobs", "1"}, tc.args...)
		code := Run(context.Background(), args, deps)
		entries, _ := os.ReadDir(dir)
		if code != tc.wantCode || len(entries) != tc.wantSaved {
			t.Fatalf("%v: exit %d, saved %d; want exit %d, saved %d\n%s", tc.args, code, len(entries), tc.wantCode, tc.wantSaved, stderr.String())
		}
	}
}

// checkedMedia saves the episode ID as its content and rejects an existing
// file whose content is "truncated".
type checkedMedia struct {
	outageMedia
	checked []string
}

func (m *checkedMedia) CheckExistingEpisode(_ context.Context, path string, _ time.Duration) error {
	m.checked = append(m.checked, filepath.Base(path))
	if data, _ := os.ReadFile(path); string(data) == "truncated" {
		return errors.New(`truncated MP4: "mdat" box at offset 72 needs 108 bytes, file has 60`)
	}
	return nil
}

func TestDownloadRefetchesIncompleteExistingEpisodes(t *testing.T) {
	svc := &quotaService{detailCatalog: newDetailCatalog(), quota: 100}
	dir := t.TempDir()
	targets := outageTargets(dir, svc.episodes)
	for i, content := range []string{"truncated", "whole", ""} {
		if err := os.WriteFile(targets[i].path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	m := &checkedMedia{}
	var stdout, stderr bytes.Buffer
	deps := Dependencies{Service: svc, Media: m, Stdout: &stdout, Stderr: &stderr}
	if err := downloadEpisodes(context.Background(), deps, nil, targets, 1, "", 0, time.Millisecond); err != nil {
		t.Fatalf("download failed: %v\n%s", err, stderr.String())
	}
	for i, want := range []string{targets[0].episode.ID, "whole", targets[2].episode.ID} {
		if data, err := os.ReadFile(targets[i].path); err != nil || string(data) != want {
			t.Errorf("episode %d contents = %q, error = %v; want %q", i+1, data, err, want)
		}
	}
	if svc.used != 2 {
		t.Errorf("resolved %d episodes, want the 2 incomplete ones", svc.used)
	}
	// The empty file is refetched without a media check.
	if strings.Join(m.checked, ",") != "第001集.mp4,第002集.mp4" {
		t.Errorf("checked %v", m.checked)
	}
	for _, want := range []string{
		"ohg: episode 1: existing file " + targets[0].path + ` is incomplete (truncated MP4: "mdat" box`,
		"ohg: episode 3: existing file " + targets[2].path + " is incomplete (empty file)",
	} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("stderr lacks %q:\n%s", want, stderr.String())
		}
	}
	if !strings.Contains(stdout.String(), "2\t"+targets[1].path+"\texists") {
		t.Errorf("stdout lacks the kept episode:\n%s", stdout.String())
	}
}

// A check cut off by Ctrl-C says nothing about the file, which stays.
func TestDownloadKeepsExistingEpisodeWhenCheckIsCancelled(t *testing.T) {
	svc := &quotaService{detailCatalog: newDetailCatalog(), quota: 100}
	targets := outageTargets(t.TempDir(), svc.episodes[:1])
	if err := os.WriteFile(targets[0].path, []byte("truncated"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	deps := Dependencies{Service: svc, Media: &checkedMedia{}, Stdout: io.Discard, Stderr: io.Discard}
	if _, _, err := downloadEpisode(ctx, deps, nil, targets[0].episode, targets[0].path, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if data, err := os.ReadFile(targets[0].path); err != nil || string(data) != "truncated" {
		t.Fatalf("file = %q, %v; want it kept", data, err)
	}
}
