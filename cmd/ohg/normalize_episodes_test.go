package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/beilunyang/openhongguo/internal/media"
)

// normalizeFixture runs ffmpeg, skipping the test when libx265 is missing.
type normalizeFixture struct {
	t      *testing.T
	script string
}

func newNormalizeFixture(t *testing.T) normalizeFixture {
	t.Helper()
	for _, tool := range []string{"bash", "ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	script, err := filepath.Abs("../../scripts/normalize-episodes.sh")
	if err != nil {
		t.Fatal(err)
	}
	return normalizeFixture{t: t, script: script}
}

// clip writes a 2-second HEVC episode with AAC audio. x265's info SEI would
// put the frame size into every decoder configuration, so it is off.
func (f normalizeFixture) clip(path, size, rate, color string, x265Params ...string) {
	f.t.Helper()
	params := strings.Join(append([]string{"info=0:log-level=error"}, x265Params...), ":")
	out, err := exec.Command("ffmpeg", "-v", "error", "-nostdin", "-y",
		"-f", "lavfi", "-i", "color=c="+color+":s="+size+":r="+rate+":d=2", "-f", "lavfi", "-i", "sine=d=2",
		"-map", "0:v", "-map", "1:a", "-c:v", "libx265", "-g", "10",
		"-x265-params", params, "-tag:v", "hvc1", "-c:a", "aac", path).CombinedOutput()
	if err != nil {
		f.t.Skipf("no libx265 encoder: %s", out)
	}
}

func (f normalizeFixture) run(dir string) (int, string) {
	f.t.Helper()
	cmd := exec.Command("bash", f.script, dir)
	cmd.Env = envWithOverrides(map[string]string{"JOBS": "2"})
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), stderr.String()
	} else if err != nil {
		f.t.Fatal(err)
	}
	return 0, stderr.String()
}

// video returns width,height,tag of the first video stream.
func (f normalizeFixture) video(path string) string {
	f.t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=width,height,codec_tag_string", "-of", "default=noprint_wrappers=1", path).Output()
	if err != nil {
		f.t.Fatalf("ffprobe %s: %v", path, err)
	}
	v := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		k, val, _ := strings.Cut(line, "=")
		v[k] = val
	}
	return v["width"] + "," + v["height"] + "," + v["codec_tag_string"]
}

// frames returns the MD5 of every decoded frame, failing on decoder errors.
func (f normalizeFixture) frames(path string, filter ...string) string {
	f.t.Helper()
	args := append([]string{"-v", "error", "-nostdin", "-i", path, "-map", "0:v:0"}, filter...)
	cmd := exec.Command("ffmpeg", append(args, "-f", "framemd5", "-")...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil || stderr.Len() != 0 {
		f.t.Fatalf("decode %s: %v: %s", path, err, stderr.String())
	}
	var hashes []string
	for _, line := range strings.Split(string(out), "\n") {
		if line != "" && line[0] != '#' {
			fields := strings.Split(line, ",")
			hashes = append(hashes, strings.TrimSpace(fields[len(fields)-1]))
		}
	}
	return strings.Join(hashes, " ")
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Episodes coded at different widths keep different SPSs after cropping, so
// they get in-band parameter sets and hev1, merge without re-encoding, and
// decode to the original pictures cropped to the smallest size.
func TestNormalizeEpisodesInBand(t *testing.T) {
	f := newNormalizeFixture(t)
	dir := filepath.Join(t.TempDir(), "第1季")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	ep1, ep2 := filepath.Join(dir, "第001集.mp4"), filepath.Join(dir, "第002集.mp4")
	f.clip(ep1, "64x64", "10", "red")
	f.clip(ep2, "66x64", "10", "blue") // coded 72 wide, cropped to 66
	orig1, orig2 := readFile(t, ep1), readFile(t, ep2)
	want1, want2 := f.frames(ep1), f.frames(ep2, "-vf", "crop=64:64:0:0")

	if code, stderr := f.run(dir); code != 0 || !strings.Contains(stderr, "target 64x64, hev1") {
		t.Fatalf("exit %d:\n%s", code, stderr)
	}
	for path, want := range map[string]string{ep1: want1, ep2: want2} {
		if got := f.video(path); got != "64,64,hev1" {
			t.Fatalf("%s video = %s, want 64,64,hev1", path, got)
		}
		if got := f.frames(path); got != want {
			t.Fatalf("%s decodes to other frames", path)
		}
	}
	if !bytes.Equal(readFile(t, filepath.Join(dir, "originals", "第001集.mp4")), orig1) ||
		!bytes.Equal(readFile(t, filepath.Join(dir, "originals", "第002集.mp4")), orig2) {
		t.Fatal("originals/ does not hold the original files")
	}
	if code, stderr := f.run(dir); code != 0 || !strings.Contains(stderr, "0 of 2 episodes to rewrite") {
		t.Fatalf("second run: exit %d:\n%s", code, stderr)
	}

	out := filepath.Join(t.TempDir(), "merged.mp4")
	episodes := []media.EpisodeFile{{Name: "第001集.mp4"}, {Name: "第002集.mp4"}, {Name: "第001集.mp4"}}
	if err := media.ConcatVerified(context.Background(), dir, episodes, out); err != nil {
		t.Fatal(err)
	}
	if got := f.video(out); got != "64,64,hev1" {
		t.Fatalf("merged video = %s, want 64,64,hev1", got)
	}
	if got, want := f.frames(out), want1+" "+want2+" "+want1; got != want {
		t.Fatal("merged file decodes to other frames than the episodes")
	}
}

// Episodes coded at one width differ only in their conformance windows, so
// cropping alone makes their configurations identical and they stay hvc1.
// An episode that already matches is left alone; a re-encode next to its
// original is rebuilt from the original.
func TestNormalizeEpisodesCropOnly(t *testing.T) {
	f := newNormalizeFixture(t)
	dir := t.TempDir()
	ep1, ep2 := filepath.Join(dir, "第001集.mp4"), filepath.Join(dir, "第002集.mp4")
	f.clip(ep1, "66x64", "10", "red")
	if err := os.Mkdir(filepath.Join(dir, "originals"), 0o755); err != nil {
		t.Fatal(err)
	}
	orig2 := filepath.Join(dir, "originals", "第002集.mp4")
	f.clip(orig2, "70x64", "10", "blue")
	f.clip(ep2, "70x64", "10", "green") // stands in for a re-encode
	orig1 := readFile(t, ep1)
	want2 := f.frames(orig2, "-vf", "crop=66:64:0:0")

	if code, stderr := f.run(dir); code != 0 || !strings.Contains(stderr, "target 66x64, hvc1") ||
		!strings.Contains(stderr, "1 of 2 episodes to rewrite") {
		t.Fatalf("exit %d:\n%s", code, stderr)
	}
	if !bytes.Equal(readFile(t, ep1), orig1) {
		t.Fatal("an episode already at the target was rewritten")
	}
	if _, err := os.Stat(filepath.Join(dir, "originals", "第001集.mp4")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("untouched episode moved to originals/: %v", err)
	}
	if got := f.video(ep2); got != "66,64,hvc1" {
		t.Fatalf("video = %s, want 66,64,hvc1", got)
	}
	if f.frames(ep2) != want2 {
		t.Fatal("rebuilt episode does not decode to its original's frames")
	}
	out := filepath.Join(t.TempDir(), "merged.mp4")
	if err := media.ConcatVerified(context.Background(), dir, []media.EpisodeFile{{Name: "第001集.mp4"}, {Name: "第002集.mp4"}}, out); err != nil {
		t.Fatal(err)
	}
}

// Episodes that need re-encoding get exit 3 before anything is touched:
// different time bases, or, when only the in-band form would merge them,
// different reordering depths, around which FFmpeg mistimes frames.
func TestNormalizeEpisodesDeclines(t *testing.T) {
	f := newNormalizeFixture(t)
	for _, tc := range []struct {
		name, size2, rate2, why string
		params2                 []string
	}{
		{name: "time base", size2: "64x64", rate2: "12", why: "differ"},
		{name: "reorder depth", size2: "66x64", rate2: "10", params2: []string{"bframes=0"}, why: "reordering limits"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			ep1, ep2 := filepath.Join(dir, "第001集.mp4"), filepath.Join(dir, "第002集.mp4")
			f.clip(ep1, "64x64", "10", "red")
			f.clip(ep2, tc.size2, tc.rate2, "blue", tc.params2...)
			orig1, orig2 := readFile(t, ep1), readFile(t, ep2)
			code, stderr := f.run(dir)
			if code != 3 || !strings.Contains(stderr, "cannot normalize without re-encoding") || !strings.Contains(stderr, tc.why) {
				t.Fatalf("exit %d, want 3 (%s):\n%s", code, tc.why, stderr)
			}
			if !bytes.Equal(readFile(t, ep1), orig1) || !bytes.Equal(readFile(t, ep2), orig2) {
				t.Fatal("episodes changed")
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 2 {
				t.Fatalf("directory holds %v, %v; want the two episodes only", entries, err)
			}
		})
	}
}
