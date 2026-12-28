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

// inBandClip writes a 2-second hev1 episode whose VPS/SPS/PPS also come
// before every keyframe, as some masters ship them. FFmpeg's MP4 muxer
// keeps in-band parameter sets only under hev1.
func (f normalizeFixture) inBandClip(path, size, color string, x265Params ...string) {
	f.t.Helper()
	raw := path + ".hevc"
	defer os.Remove(raw)
	params := strings.Join(append([]string{"info=0:log-level=error:repeat-headers=1"}, x265Params...), ":")
	for _, args := range [][]string{
		{"-f", "lavfi", "-i", "color=c=" + color + ":s=" + size + ":r=10:d=2", "-c:v", "libx265", "-g", "10",
			"-x265-params", params, "-f", "hevc", raw},
		{"-r", "10", "-i", raw, "-f", "lavfi", "-i", "sine=d=2", "-map", "0:v", "-map", "1:a",
			"-c:v", "copy", "-tag:v", "hev1", "-c:a", "aac", path},
	} {
		if out, err := exec.Command("ffmpeg", append([]string{"-v", "error", "-nostdin", "-y"}, args...)...).CombinedOutput(); err != nil {
			f.t.Skipf("no libx265 encoder: %s", out)
		}
	}
}

// limits runs scripts/hevc-limits.py, skipping the test without python3.
func (f normalizeFixture) limits(args ...string) string {
	f.t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		f.t.Skip("python3 is not installed")
	}
	out, err := exec.Command("python3", append([]string{"-I", filepath.Join(filepath.Dir(f.script), "hevc-limits.py")}, args...)...).Output()
	if err != nil {
		f.t.Fatalf("hevc-limits.py %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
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

// Masters whose SPSs declare different reordering depths still merge in the
// in-band form: the shallower episode gets the deeper limits written into its
// VPS and SPS, which keeps every picture, so FFmpeg decodes each episode and
// every join exactly. Its own in-band parameter sets, which would override
// the raised ones, are dropped first and the raised ones repeated instead.
func TestNormalizeEpisodesRaisesLimits(t *testing.T) {
	f := newNormalizeFixture(t)
	dir := t.TempDir()
	ep1, ep2 := filepath.Join(dir, "第001集.mp4"), filepath.Join(dir, "第002集.mp4")
	f.clip(ep1, "64x64", "10", "red")
	f.inBandClip(ep2, "66x64", "blue", "bframes=0") // no reordering, a smaller buffer
	deep, shallow := f.limits("limits", ep1), f.limits("limits", ep2)
	if deep == shallow || f.limits("inband", ep2) != "same" {
		t.Fatalf("fixture: limits %q and %q, want them to differ with in-band parameter sets", deep, shallow)
	}
	orig1, orig2 := readFile(t, ep1), readFile(t, ep2)
	want1, want2 := f.frames(ep1), f.frames(ep2, "-vf", "crop=64:64:0:0")

	code, stderr := f.run(dir)
	if code != 0 || !strings.Contains(stderr, "raising the picture buffering limits of 1 episode(s) from "+shallow+" to "+deep) ||
		!strings.Contains(stderr, "target 64x64, hev1") {
		t.Fatalf("exit %d:\n%s", code, stderr)
	}
	for path, want := range map[string]string{ep1: want1, ep2: want2} {
		if got := f.video(path); got != "64,64,hev1" {
			t.Fatalf("%s video = %s, want 64,64,hev1", path, got)
		}
		if got := f.frames(path); got != want {
			t.Fatalf("%s decodes to other frames", path)
		}
		if got := f.limits("limits", path); got != deep {
			t.Fatalf("%s declares %q, want %q", path, got, deep)
		}
	}
	if !bytes.Equal(readFile(t, filepath.Join(dir, "originals", "第001集.mp4")), orig1) ||
		!bytes.Equal(readFile(t, filepath.Join(dir, "originals", "第002集.mp4")), orig2) {
		t.Fatal("originals/ does not hold the original files")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 3 {
		t.Fatalf("directory holds %v, %v; want the two episodes and originals/", entries, err)
	}
	if code, stderr := f.run(dir); code != 0 || !strings.Contains(stderr, "0 of 2 episodes to rewrite") {
		t.Fatalf("second run: exit %d:\n%s", code, stderr)
	}

	out := filepath.Join(t.TempDir(), "merged.mp4")
	episodes := []media.EpisodeFile{{Name: "第001集.mp4"}, {Name: "第002集.mp4"}, {Name: "第001集.mp4"}}
	if err := media.ConcatVerified(context.Background(), dir, episodes, out); err != nil {
		t.Fatal(err)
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

// Masters at different frame rates count time in different time bases. Every
// episode moves to the common multiple, where each packet keeps its exact
// time, so they merge without re-encoding at their own frame rates.
func TestNormalizeEpisodesTimeBases(t *testing.T) {
	probe := func(t *testing.T, path, entries string) string {
		t.Helper()
		out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0",
			"-show_entries", entries, "-of", "csv=p=0", path).Output()
		if err != nil {
			t.Fatalf("ffprobe %s: %v", path, err)
		}
		return strings.TrimSpace(string(out))
	}
	for _, tc := range []struct {
		name, size1, size2, rate2, timescale2, size, tag, timeBase, rewrite string
	}{
		{name: "frame rates", size1: "64x64", size2: "66x64", rate2: "12", size: "64,64", tag: "hev1", timeBase: "1/61440", rewrite: "2 of 2"},
		// The same master at twice the timescale: the first episode moves to
		// it, and the second is already there. At 66 wide the SPS already has
		// the conformance window that cropping writes.
		{name: "one already there", size1: "66x64", size2: "66x64", rate2: "10", timescale2: "20480", size: "66,64", tag: "hvc1", timeBase: "1/20480", rewrite: "1 of 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNormalizeFixture(t) // the subtest's t, which clip may skip
			dir := t.TempDir()
			ep1, ep2 := filepath.Join(dir, "第001集.mp4"), filepath.Join(dir, "第002集.mp4")
			f.clip(ep1, tc.size1, "10", "red")
			f.clip(ep2, tc.size2, tc.rate2, "blue")
			if tc.timescale2 != "" {
				src := filepath.Join(t.TempDir(), "src.mp4")
				if err := os.Rename(ep2, src); err != nil {
					t.Fatal(err)
				}
				if out, err := exec.Command("ffmpeg", "-v", "error", "-nostdin", "-i", src, "-map", "0", "-c", "copy",
					"-tag:v", "hvc1", "-video_track_timescale", tc.timescale2, ep2).CombinedOutput(); err != nil {
					t.Fatalf("remux: %v: %s", err, out)
				}
			}
			if tb1, tb2 := probe(t, ep1, "stream=time_base"), probe(t, ep2, "stream=time_base"); tb1 == tb2 {
				t.Fatalf("fixture: both time bases are %s", tb1)
			}
			crop := []string{"-vf", "crop=" + strings.Replace(tc.size, ",", ":", 1) + ":0:0"}
			want1, want2 := f.frames(ep1, crop...), f.frames(ep2, crop...)
			times := map[string]string{ep1: probe(t, ep1, "packet=pts_time,dts_time"), ep2: probe(t, ep2, "packet=pts_time,dts_time")}

			code, stderr := f.run(dir)
			if code != 0 || !strings.Contains(stderr, "converting them exactly to "+tc.timeBase) ||
				!strings.Contains(stderr, tc.rewrite+" episodes to rewrite") {
				t.Fatalf("exit %d:\n%s", code, stderr)
			}
			for path, want := range times {
				if got := f.video(path); got != tc.size+","+tc.tag {
					t.Fatalf("%s video = %s, want %s,%s", path, got, tc.size, tc.tag)
				}
				if got := probe(t, path, "stream=time_base"); got != tc.timeBase {
					t.Fatalf("%s time base = %s, want %s", path, got, tc.timeBase)
				}
				if got := probe(t, path, "packet=pts_time,dts_time"); got != want {
					t.Fatalf("%s packet times changed:\n%s\nwant\n%s", path, got, want)
				}
			}
			if code, stderr := f.run(dir); code != 0 || !strings.Contains(stderr, "0 of 2 episodes to rewrite") {
				t.Fatalf("second run: exit %d:\n%s", code, stderr)
			}

			out := filepath.Join(t.TempDir(), "merged.mp4")
			episodes := []media.EpisodeFile{{Name: "第001集.mp4"}, {Name: "第002集.mp4"}, {Name: "第001集.mp4"}}
			if err := media.ConcatVerified(context.Background(), dir, episodes, out); err != nil {
				t.Fatal(err)
			}
			// Passthrough, since the merge changes frame rate mid-file.
			if got, want := f.frames(out, "-fps_mode", "passthrough"), want1+" "+want2+" "+want1; got != want {
				t.Fatal("merged file decodes to other frames than the episodes")
			}
		})
	}
}

// Episodes that need re-encoding get exit 3 before anything is touched:
// frame sizes too far apart, or, when only the in-band form would merge them,
// limits that cannot be raised to match, such as a different number of
// temporal sub-layers.
func TestNormalizeEpisodesDeclines(t *testing.T) {
	for _, tc := range []struct {
		name, size2, rate2, why string
		params2                 []string
	}{
		{name: "frame size", size2: "96x64", rate2: "10", why: "more than MAX_CROP=16"},
		{name: "temporal sub-layers", size2: "66x64", rate2: "10", params2: []string{"temporal-layers=1"}, why: "temporal sub-layers"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNormalizeFixture(t) // the subtest's t, which clip may skip
			if _, err := exec.LookPath("python3"); err != nil && tc.params2 != nil {
				t.Skip("python3 is not installed")
			}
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
