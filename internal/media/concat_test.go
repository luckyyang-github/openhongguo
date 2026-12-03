package media

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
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
