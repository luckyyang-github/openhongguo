package media

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestConcatRejectsInvalidInputs(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "out.mp4")
	for _, files := range [][]EpisodeFile{nil, {{Name: "../part.mp4"}}, {{Name: "a\nb.mp4"}}} {
		if err := Concat(context.Background(), dir, files, out); err == nil {
			t.Fatalf("accepted %+v", files)
		}
	}
	if err := os.WriteFile(out, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Concat(context.Background(), dir, []EpisodeFile{{Name: "out.mp4"}}, out); !errors.Is(err, os.ErrExist) {
		t.Fatalf("merging onto input: %v", err)
	}
	if data, err := os.ReadFile(out); err != nil || string(data) != "original" {
		t.Fatalf("input changed: %q, %v", data, err)
	}
}

func TestConcatWithFFmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not installed")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe is not installed")
	}
	dir := filepath.Join(t.TempDir(), "分集 '目录'")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	runFFmpeg := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("ffmpeg", append([]string{"-v", "error", "-nostdin"}, args...)...)
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("ffmpeg %v: %v: %s", args, err, b)
		}
		return string(b)
	}
	frameHashes := func(path string) []string {
		t.Helper()
		records := runFFmpeg("-i", path, "-map", "0:v:0", "-f", "framemd5", "-")
		var hashes []string
		for _, line := range strings.Split(records, "\n") {
			if line != "" && line[0] != '#' {
				fields := strings.Fields(line)
				hashes = append(hashes, fields[len(fields)-1])
			}
		}
		return hashes
	}
	files := []EpisodeFile{{Name: "第2集 '红'.mp4", ExpectedDuration: 2 * time.Second}, {Name: "第1集 蓝.mp4"}}
	var want []string
	for i, clip := range []struct{ color, seconds string }{{"red", "1"}, {"blue", "2"}} {
		path := filepath.Join(dir, files[i].Name)
		runFFmpeg("-f", "lavfi", "-i", "color=c="+clip.color+":s=32x32:r=2:d="+clip.seconds,
			"-f", "lavfi", "-i", "sine=d="+clip.seconds, "-c:v", "mpeg4", "-c:a", "aac", path)
		want = append(want, frameHashes(path)...)
	}
	out := filepath.Join(t.TempDir(), "合并.mp4")
	if err := Concat(context.Background(), dir, files, out); err != nil {
		t.Fatal(err)
	}
	if got := frameHashes(out); len(want) != 6 || !reflect.DeepEqual(want, got) {
		t.Fatalf("frame hashes = %v; want %v", got, want)
	}
	runFFmpeg("-i", out, "-map", "0:a:0", "-f", "null", "-")
	runFFmpeg("-i", filepath.Join(dir, files[1].Name), "-map", "0", "-c", "copy",
		"-video_track_timescale", "1000", filepath.Join(dir, "other-timescale.mp4"))
	failedDir := t.TempDir()
	if err := Concat(context.Background(), dir, []EpisodeFile{files[0], {Name: "other-timescale.mp4"}}, filepath.Join(failedDir, "out.mp4")); err == nil || !strings.Contains(err.Error(), "stream formats differ") {
		t.Fatalf("different time bases: %v", err)
	}
	// Quarter-pixel prediction changes the decoder configuration while codec,
	// dimensions, pixel format, time base, and audio format stay the same.
	runFFmpeg("-f", "lavfi", "-i", "color=c=blue:s=32x32:r=2:d=1",
		"-f", "lavfi", "-i", "sine=d=1", "-c:v", "mpeg4", "-flags:v", "+qpel", "-c:a", "aac",
		filepath.Join(dir, "other-config.mp4"))
	if err := Concat(context.Background(), dir, []EpisodeFile{files[0], {Name: "other-config.mp4"}}, filepath.Join(failedDir, "out.mp4")); err == nil || !strings.Contains(err.Error(), "stream formats differ") {
		t.Fatalf("different codec configuration: %v", err)
	}
	// A broken episode after a good one must not publish the good prefix.
	if err := os.WriteFile(filepath.Join(dir, "bad.mp4"), []byte("not an MP4"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Concat(context.Background(), dir, []EpisodeFile{files[0], {Name: "bad.mp4"}}, filepath.Join(failedDir, "out.mp4")); err == nil {
		t.Fatal("merged corrupt episode")
	}
	if files, err := os.ReadDir(failedDir); err != nil || len(files) != 0 {
		t.Fatalf("files after failure = %v, %v", files, err)
	}
}

// Joins must be seamless: frames evenly spaced across them, and exactly as
// much decoded audio as video. Each clip has a longer audio track than video,
// like Hongguo's episodes, and the middle one has a different sample rate,
// standing in for the HE-AACv2 episodes a series mixes with AAC-LC ones.
func TestConcatJoinsSeamlessly(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	dir := t.TempDir()
	run := func(args ...string) []byte {
		t.Helper()
		b, err := exec.Command(args[0], args[1:]...).Output()
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return b
	}
	clip := func(name, color string, rate int) EpisodeFile {
		t.Helper()
		run("ffmpeg", "-v", "error", "-nostdin",
			"-f", "lavfi", "-i", "color=c="+color+":s=32x32:r=10:d=2",
			"-f", "lavfi", "-i", "sine=d=2.05:sample_rate="+strconv.Itoa(rate),
			"-c:v", "mpeg4", "-c:a", "aac", filepath.Join(dir, name))
		return EpisodeFile{Name: name, ExpectedDuration: 2 * time.Second}
	}
	files := []EpisodeFile{clip("1.mp4", "red", 44100), clip("2.mp4", "green", 48000), clip("3.mp4", "blue", 44100)}
	before, err := os.ReadFile(filepath.Join(dir, "2.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	outDir := t.TempDir()
	out := filepath.Join(outDir, "out.mp4")
	if err := Concat(context.Background(), dir, files, out); err != nil {
		t.Fatal(err)
	}

	var pts []float64
	for _, line := range strings.Fields(string(run("ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "packet=pts_time", "-of", "csv=p=0", out))) {
		v, err := strconv.ParseFloat(line, 64)
		if err != nil {
			t.Fatal(err)
		}
		pts = append(pts, v)
	}
	slices.Sort(pts)
	if len(pts) != 60 || pts[0] != 0 {
		t.Fatalf("video frames %d starting at %v, want 60 from 0", len(pts), pts)
	}
	for i := 1; i < len(pts); i++ {
		if math.Abs(pts[i]-pts[i-1]-0.1) > 0.001 {
			t.Fatalf("frame interval %.4fs before %.3fs, want 0.1s", pts[i]-pts[i-1], pts[i])
		}
	}
	// Copied AAC packets would replay each later clip's encoder priming,
	// adding at least one 1024-sample frame per join. The decoder trims the
	// single priming at the start, so only the final frame's padding remains.
	pcm := run("ffmpeg", "-v", "error", "-nostdin", "-i", out, "-map", "0:a:0", "-ac", "1", "-f", "s16le", "-")
	if samples := len(pcm) / 2; samples < 6*44100 || samples >= 6*44100+1024 {
		t.Fatalf("decoded %d audio samples, want %d plus less than one frame", samples, 6*44100)
	}
	if b, err := exec.Command("ffmpeg", "-v", "error", "-nostdin", "-i", out, "-f", "null", "-").CombinedOutput(); err != nil || len(b) > 0 {
		t.Fatalf("decode merged file: %v: %s", err, b)
	}
	if after, err := os.ReadFile(filepath.Join(dir, "2.mp4")); err != nil || !bytes.Equal(after, before) {
		t.Fatalf("source episode changed: %v", err)
	}
	if entries, err := os.ReadDir(outDir); err != nil || len(entries) != 1 {
		t.Fatalf("files next to the output: %v, %v", entries, err)
	}

	if err := verifyFile(dir, files, out); err != nil {
		t.Fatalf("verify: %v", err)
	}
	for name, wrong := range map[string][]EpisodeFile{
		"swapped":  {files[1], files[0], files[2]},
		"missing":  files[:2],
		"repeated": {files[0], files[1], files[2], files[2]},
	} {
		if err := verifyFile(dir, wrong, out); err == nil {
			t.Fatalf("verify accepted %s episodes", name)
		}
	}
}

// A damaged episode must fail the merge, not yield a short one. The index
// is at the front, so probing still succeeds; the media data is cut short.
func TestConcatRejectsTruncatedEpisode(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	dir := t.TempDir()
	for _, name := range []string{"1.mp4", "2.mp4"} {
		cmd := exec.Command("ffmpeg", "-v", "error", "-nostdin",
			"-f", "lavfi", "-i", "testsrc=s=64x64:r=10:d=4", "-f", "lavfi", "-i", "sine=d=4",
			"-c:v", "mpeg4", "-c:a", "aac", "-movflags", "+faststart", filepath.Join(dir, name))
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("create %s: %v: %s", name, err, b)
		}
	}
	info, err := os.Stat(filepath.Join(dir, "2.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(filepath.Join(dir, "2.mp4"), info.Size()/2); err != nil {
		t.Fatal(err)
	}
	outDir := t.TempDir()
	files := []EpisodeFile{{Name: "1.mp4"}, {Name: "2.mp4"}}
	if err := Concat(context.Background(), dir, files, filepath.Join(outDir, "out.mp4")); err == nil {
		t.Fatal("merged a truncated episode")
	}
	if entries, err := os.ReadDir(outDir); err != nil || len(entries) != 0 {
		t.Fatalf("files after failure = %v, %v", entries, err)
	}
}

// The audio edit list must cover every sample fed to the encoder. Counted
// in the default 1 ms movie timescale, its length rounds down, and when the
// last sample sits just past an AAC frame boundary the demuxer drops that
// whole frame, so the merge decodes short of the video and fails its check
// (2026-12-18, a 150-episode merge came back 21 samples short). 659 frames
// at 30 fps are 968730 samples at 44.1 kHz, 26 past a frame boundary, which
// the 1 ms edit list cut back to 968704.
func TestConcatVerifiedKeepsLastAudioSamples(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	dir := t.TempDir()
	if b, err := exec.Command("ffmpeg", "-v", "error", "-nostdin",
		"-f", "lavfi", "-i", "color=c=red:s=32x32:r=30", "-f", "lavfi", "-i", "sine=d=23:sample_rate=44100",
		"-map", "0:v", "-map", "1:a", "-frames:v", "659", "-c:v", "mpeg4", "-c:a", "aac",
		filepath.Join(dir, "1.mp4")).CombinedOutput(); err != nil {
		t.Fatalf("create episode: %v: %s", err, b)
	}
	out := filepath.Join(t.TempDir(), "out.mp4")
	if err := ConcatVerified(context.Background(), dir, []EpisodeFile{{Name: "1.mp4"}}, out); err != nil {
		t.Fatal(err)
	}
}

// verifyFile checks a published merge the way ConcatVerified checks its
// temporary file.
func verifyFile(dir string, episodes []EpisodeFile, output string) error {
	probes, err := probeEpisodes(context.Background(), dir, episodes)
	if err != nil {
		return err
	}
	return verifyMerged(context.Background(), dir, episodes, probes, output, output)
}

func makeClips(t *testing.T, dir string, codec string, extra ...string) []EpisodeFile {
	t.Helper()
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	var files []EpisodeFile
	for _, color := range []string{"red", "blue"} {
		name := color + ".mp4"
		args := append([]string{"-v", "error", "-nostdin",
			"-f", "lavfi", "-i", "color=c=" + color + ":s=64x64:r=10:d=2", "-f", "lavfi", "-i", "sine=d=2",
			"-map", "0:v", "-map", "1:a"}, extra...)
		args = append(args, "-c:v", codec, "-g", "10", "-c:a", "aac", filepath.Join(dir, name))
		if b, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
			if codec != "mpeg4" {
				t.Skipf("no %s encoder: %s", codec, b)
			}
			t.Fatalf("create %s: %v: %s", name, err, b)
		}
		files = append(files, EpisodeFile{Name: name})
	}
	return files
}

// The concat demuxer's auto_convert would add parameter sets to H.264
// keyframes, so the merged packets would no longer match the episodes'.
func TestConcatVerifiedKeepsH264Packets(t *testing.T) {
	dir := t.TempDir()
	files := makeClips(t, dir, "libx264")
	out := filepath.Join(t.TempDir(), "out.mp4")
	if err := ConcatVerified(context.Background(), dir, files, out); err != nil {
		t.Fatal(err)
	}
}

// A second audio track would be lost with the episodes, so a merge meant to
// replace them is refused before anything is written.
func TestConcatVerifiedRefusesDroppedStreams(t *testing.T) {
	dir := t.TempDir()
	files := makeClips(t, dir, "mpeg4", "-map", "1:a")
	outDir := t.TempDir()
	err := ConcatVerified(context.Background(), dir, files, filepath.Join(outDir, "out.mp4"))
	if err == nil || !strings.Contains(err.Error(), "keeps only one video and one audio stream") {
		t.Fatalf("merged episodes with two audio tracks: %v", err)
	}
	if entries, err := os.ReadDir(outDir); err != nil || len(entries) != 0 {
		t.Fatalf("files after refusal = %v, %v", entries, err)
	}
	// A plain merge, which keeps the episodes, still joins them.
	if err := Concat(context.Background(), dir, files, filepath.Join(outDir, "out.mp4")); err != nil {
		t.Fatal(err)
	}
}

// HEVC episodes whose parameter sets differ cannot share an hvc1 sample
// entry. Tagged hev1 with their parameter sets in-band, as
// scripts/normalize-episodes.sh leaves them, they merge into one hev1 track
// that decodes to every episode's frames.
func TestConcatVerifiedSwitchesHEV1ParameterSets(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	dir := t.TempDir()
	// SAO and sign hiding change the SPS and PPS; the reorder depth stays the
	// same, as normalize-episodes.sh requires for the in-band form.
	params := []string{"info=0:log-level=error:ref=3:bframes=2:sao=0:signhide=0", "info=0:log-level=error:ref=3:bframes=2"}
	makeHEVC := func(name, color, x265Params string, extra ...string) {
		t.Helper()
		args := append([]string{"-v", "error", "-nostdin",
			"-f", "lavfi", "-i", "color=c=" + color + ":s=64x64:r=10:d=2", "-f", "lavfi", "-i", "sine=d=2",
			"-map", "0:v", "-map", "1:a", "-c:v", "libx265", "-g", "10", "-x265-params", x265Params,
			"-c:a", "aac"}, extra...)
		if b, err := exec.Command("ffmpeg", append(args, filepath.Join(dir, name))...).CombinedOutput(); err != nil {
			t.Skipf("no libx265 encoder: %s", b)
		}
	}
	frameHashes := func(dir, name string) []string {
		t.Helper()
		var stderr bytes.Buffer
		cmd := exec.Command("ffmpeg", "-v", "error", "-nostdin", "-i", filepath.Join(dir, name),
			"-map", "0:v:0", "-f", "framemd5", "-")
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil || stderr.Len() != 0 {
			t.Fatalf("decode %s: %v: %s", name, err, stderr.String())
		}
		var hashes []string
		for _, line := range strings.Split(string(out), "\n") {
			if line != "" && line[0] != '#' {
				fields := strings.Split(line, ",")
				hashes = append(hashes, strings.TrimSpace(fields[len(fields)-1]))
			}
		}
		return hashes
	}

	makeHEVC("a-hvc1.mp4", "red", params[0], "-tag:v", "hvc1")
	makeHEVC("b-hvc1.mp4", "blue", params[1], "-tag:v", "hvc1")
	outDir := t.TempDir()
	err := ConcatVerified(context.Background(), dir, []EpisodeFile{{Name: "a-hvc1.mp4"}, {Name: "b-hvc1.mp4"}}, filepath.Join(outDir, "hvc1.mp4"))
	if !errors.Is(err, ErrStreamMismatch) {
		t.Fatalf("merged hvc1 episodes with different parameter sets: %v", err)
	}

	// Tagged hev1 straight from the encoder, the parameter sets stay in the
	// sample entry only, so the episodes cannot switch and are refused.
	makeHEVC("a-tag-only.mp4", "red", params[0], "-tag:v", "hev1")
	makeHEVC("b-tag-only.mp4", "blue", params[1], "-tag:v", "hev1")
	err = ConcatVerified(context.Background(), dir, []EpisodeFile{{Name: "a-tag-only.mp4"}, {Name: "b-tag-only.mp4"}}, filepath.Join(outDir, "tag-only.mp4"))
	if !errors.Is(err, ErrStreamMismatch) || !strings.Contains(err.Error(), "no in-band parameter sets") {
		t.Fatalf("merged hev1 episodes without in-band parameter sets: %v", err)
	}

	// As normalize-episodes.sh does: remuxing from MP4 through
	// hevc_mp4toannexb puts the parameter sets before every IRAP picture.
	// (On an encoder's Annex B output the filter adds nothing.)
	for _, name := range []string{"a", "b"} {
		cmd := exec.Command("ffmpeg", "-v", "error", "-nostdin", "-i", filepath.Join(dir, name+"-hvc1.mp4"),
			"-map", "0", "-c", "copy", "-bsf:v", "hevc_mp4toannexb", "-tag:v", "hev1", filepath.Join(dir, name+"-hev1.mp4"))
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("remux %s: %v: %s", name, err, b)
		}
	}
	files := []EpisodeFile{{Name: "a-hev1.mp4"}, {Name: "b-hev1.mp4"}, {Name: "a-hev1.mp4"}}
	out := filepath.Join(outDir, "hev1.mp4")
	if err := ConcatVerified(context.Background(), dir, files, out); err != nil {
		t.Fatal(err)
	}
	tag, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=codec_tag_string", "-of", "csv=p=0", out).Output()
	if err != nil || strings.TrimSpace(string(tag)) != "hev1" {
		t.Fatalf("merged tag = %q, %v; want hev1", tag, err)
	}
	var want []string
	for _, file := range files {
		want = append(want, frameHashes(dir, file.Name)...)
	}
	if got := frameHashes(outDir, "hev1.mp4"); len(want) != 60 || !reflect.DeepEqual(got, want) {
		t.Fatalf("merged frames (%d) differ from the episodes' (%d)", len(got), len(want))
	}
}

func TestConcatReportsTruncatedEpisodeBeforeStreamMismatch(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	dir := t.TempDir()
	makeClip := func(name, size, seconds string) {
		t.Helper()
		cmd := exec.Command("ffmpeg", "-v", "error", "-nostdin",
			"-f", "lavfi", "-i", "color=c=blue:s="+size+":r=2:d="+seconds,
			"-f", "lavfi", "-i", "sine=d="+seconds,
			"-c:v", "mpeg4", "-c:a", "aac", filepath.Join(dir, name))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("create %s: %v: %s", name, err, out)
		}
	}
	makeClip("第001集.mp4", "32x32", "2")
	makeClip("第002集.mp4", "64x64", "2")
	makeClip("第003集.mp4", "32x32", "1")

	outDir := t.TempDir()
	files := []EpisodeFile{
		{Name: "第001集.mp4", ExpectedDuration: 2 * time.Second},
		{Name: "第002集.mp4", ExpectedDuration: 2 * time.Second},
		{Name: "第003集.mp4", ExpectedDuration: 4 * time.Second},
	}
	err := Concat(context.Background(), dir, files, filepath.Join(outDir, "out.mp4"))
	if err == nil || !strings.Contains(err.Error(), "第003集.mp4: video duration 1s, shorter than catalog duration 4s") {
		t.Fatalf("expected truncated episode error before stream mismatch, got %v", err)
	}
	if errors.Is(err, ErrStreamMismatch) {
		t.Fatalf("unexpected ErrStreamMismatch when truncated episode exists: %v", err)
	}

	files[2].ExpectedDuration = time.Second
	err = Concat(context.Background(), dir, files, filepath.Join(outDir, "out.mp4"))
	if !errors.Is(err, ErrStreamMismatch) || !strings.Contains(err.Error(), "cannot stream-copy 第001集.mp4 and 第002集.mp4: their stream formats differ") {
		t.Fatalf("expected ErrStreamMismatch once all durations pass, got %v", err)
	}
}
