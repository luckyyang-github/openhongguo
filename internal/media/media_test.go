package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func stubPlayer(t *testing.T, name, output string) *Launcher {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, name)
	body := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + shellQuote(output) + "\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return &Launcher{
		Out: io.Discard, Err: io.Discard,
		LookPath: func(string) (string, error) { return script, nil },
	}
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func TestOpenRunsSelectedPlayerWithURL(t *testing.T) {
	out := filepath.Join(t.TempDir(), "args.txt")
	l := stubPlayer(t, "mpv", out)
	if err := l.Open(context.Background(), "https://media.invalid/episode.mp4", "auto"); err != nil {
		t.Fatal(err)
	}
	args, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Fields(string(args))
	if len(got) != 2 || got[0] != "--no-resume-playback" || got[1] != "https://media.invalid/episode.mp4" {
		t.Fatalf("player args = %v", got)
	}
}

func TestOpenAcceptsDecryptedLocalFile(t *testing.T) {
	out := filepath.Join(t.TempDir(), "args.txt")
	l := stubPlayer(t, "ffplay", out)
	clear := filepath.Join(t.TempDir(), "episode.mp4")
	if err := os.WriteFile(clear, []byte("mp4"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := l.Open(context.Background(), clear, "auto"); err != nil {
		t.Fatal(err)
	}
	args, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(args), clear) {
		t.Fatalf("player args = %q", args)
	}
	if err := l.Open(context.Background(), "relative.mp4", "auto"); err == nil {
		t.Fatal("relative path was accepted")
	}
}

func TestOpenRejectsUnsupportedInput(t *testing.T) {
	l := stubPlayer(t, "mpv", filepath.Join(t.TempDir(), "args.txt"))
	if err := l.Open(context.Background(), "file:///etc/passwd", "mpv"); err == nil {
		t.Fatal("file URL was accepted")
	}
	if err := l.Open(context.Background(), "https://media.invalid/a.mp4", "nano"); err == nil || !strings.Contains(err.Error(), "unsupported player") {
		t.Fatalf("unsupported player err = %v", err)
	}
	missing := &Launcher{LookPath: func(string) (string, error) { return "", errors.New("missing") }}
	if err := missing.Open(context.Background(), "https://media.invalid/a.mp4", "auto"); err == nil || !strings.Contains(err.Error(), "no supported player") {
		t.Fatalf("missing player err = %v", err)
	}
}

func TestSaveDownloadsAndRefusesOverwrite(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/episode.mp4" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("fixture media bytes"))
	}))
	t.Cleanup(server.Close)

	l := New()
	path := filepath.Join(t.TempDir(), "episode.mp4")
	written, err := l.Save(context.Background(), server.URL+"/episode.mp4", path)
	if err != nil {
		t.Fatal(err)
	}
	if written != int64(len("fixture media bytes")) {
		t.Fatalf("written = %d", written)
	}
	body, err := os.ReadFile(path)
	if err != nil || string(body) != "fixture media bytes" {
		t.Fatalf("saved = %q err = %v", body, err)
	}
	if _, err := l.Save(context.Background(), server.URL+"/episode.mp4", path); err == nil {
		t.Fatal("existing file was overwritten")
	}
	if _, err := l.Save(context.Background(), server.URL+"/missing.mp4", filepath.Join(t.TempDir(), "x.mp4")); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("missing media err = %v", err)
	}
}

func TestDecryptInvokesFFmpegWithKey(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "ffmpeg-args.txt")
	script := filepath.Join(dir, "ffmpeg")
	body := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + shellQuote(argsFile) +
		"\nfor last; do :; done\nprintf 'decrypted' > \"$last\"\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	l := &Launcher{
		Out: io.Discard, Err: io.Discard,
		LookPath: func(string) (string, error) { return script, nil },
	}
	out := filepath.Join(dir, "out.mp4")
	key := strings.Repeat("0123456789abcdef", 2)
	n, err := l.Decrypt(context.Background(), "https://media.invalid/drm.mp4", "", key, out, 0)
	if err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatalf("wrote %d bytes", n)
	}
	raw, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	args := string(raw)
	for _, want := range []string{"-xerror", "-decryption_key", key, "-i", "https://media.invalid/drm.mp4", out} {
		if !strings.Contains(args, want) {
			t.Fatalf("missing %q in args:\n%s", want, args)
		}
	}
}

func TestDecryptRejectsBadKeyAndExistingOutput(t *testing.T) {
	l := &Launcher{Out: io.Discard, Err: io.Discard, LookPath: func(string) (string, error) { return "/bin/true", nil }}
	if _, err := l.Decrypt(context.Background(), "https://media.invalid/x.mp4", "", "zz", filepath.Join(t.TempDir(), "a.mp4"), 0); err == nil {
		t.Fatal("short key accepted")
	}
	existing := filepath.Join(t.TempDir(), "exists.mp4")
	if err := os.WriteFile(existing, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Decrypt(context.Background(), "https://media.invalid/x.mp4", "", strings.Repeat("aa", 16), existing, 0); err == nil {
		t.Fatal("existing output overwritten")
	}
}

func TestDecryptWithoutFFmpeg(t *testing.T) {
	l := &Launcher{
		Out: io.Discard, Err: io.Discard,
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
	}
	_, err := l.Decrypt(context.Background(), "https://media.invalid/x.mp4", "", strings.Repeat("aa", 16), filepath.Join(t.TempDir(), "a.mp4"), 0)
	if err == nil || !strings.Contains(err.Error(), "ffmpeg") {
		t.Fatalf("err = %v", err)
	}
}

func TestTranscodeUsesBVC2AndNVENC(t *testing.T) {
	dir := t.TempDir()
	callsFile := filepath.Join(dir, "calls.log")
	script := filepath.Join(dir, "ffmpeg")
	body := `#!/bin/sh
printf '%s\n' "$*" >> ` + shellQuote(callsFile) + `
case " $* " in
  *" -decoders "*)
    printf ' V....D bvc2                 BVC2\n'
    exit 0 ;;
  *" -f lavfi "*)
    exit 0 ;;
  *" -encoders "*)
    exit 0 ;;
esac
for last; do :; done
printf 'transcoded' > "$last"
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	l := &Launcher{
		Out: io.Discard, Err: io.Discard,
		LookPath: func(string) (string, error) { return script, nil },
	}
	key := strings.Repeat("0123456789abcdef", 2)
	out := filepath.Join(dir, "ep38.mp4")
	n, err := l.Transcode(context.Background(), "https://media.invalid/bvc2.mp4", "", key, out, 0)
	if err != nil {
		t.Fatal(err)
	}
	if n != int64(len("transcoded")) {
		t.Fatalf("written = %d", n)
	}
	raw, err := os.ReadFile(callsFile)
	if err != nil {
		t.Fatal(err)
	}
	log := string(raw)
	for _, want := range []string{"-xerror", "-decryption_key " + key, "-map 0:v:0 -map 0:a?", "-fps_mode passthrough", "-c:v hevc_nvenc", "-tag:v hvc1", "-movflags +faststart -f mp4 " + out} {
		if !strings.Contains(log, want) {
			t.Fatalf("missing %q in ffmpeg calls:\n%s", want, log)
		}
	}
	// Second call on the same Launcher should reuse cached probe without repeating -decoders.
	out2 := filepath.Join(dir, "ep39.mp4")
	if _, err := l.Transcode(context.Background(), "https://media.invalid/bvc2-2.mp4", "", key, out2, 0); err != nil {
		t.Fatal(err)
	}
	raw2, err := os.ReadFile(callsFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(raw2), "-decoders") != 1 {
		t.Fatalf("expected -decoders to be probed once, got:\n%s", string(raw2))
	}
}

func TestTranscodeFallsBackFromNVENCtoLibx265(t *testing.T) {
	dir := t.TempDir()
	callsFile := filepath.Join(dir, "calls.log")
	script := filepath.Join(dir, "ffmpeg")
	body := `#!/bin/sh
printf '%s\n' "$*" >> ` + shellQuote(callsFile) + `
case " $* " in
  *" -decoders "*)
    printf ' V....D bvc2                 BVC2\n'
    exit 0 ;;
  *" -f lavfi "*)
    case " $* " in
      *" -b_ref_mode middle "*)
        exit 1 ;;
    esac
    exit 0 ;;
  *" -encoders "*)
    printf ' V....D libx265              libx265 H.265 / HEVC\n'
    exit 0 ;;
esac
for last; do :; done
printf 'x265' > "$last"
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	l := &Launcher{
		Out: io.Discard, Err: io.Discard,
		LookPath: func(string) (string, error) { return script, nil },
	}
	out := filepath.Join(dir, "out.mp4")
	if _, err := l.Transcode(context.Background(), "https://media.invalid/clear-bvc2.mp4", "", "", out, 0); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(callsFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "-c:v libx265") || !strings.Contains(string(raw), "-tag:v hvc1") {
		t.Fatalf("expected libx265 fallback, got:\n%s", string(raw))
	}
}

func TestTranscodeRejectsFFmpegWithoutBVC2Decoder(t *testing.T) {
	dir := t.TempDir()
	callsFile := filepath.Join(dir, "calls.log")
	script := filepath.Join(dir, "ffmpeg")
	body := `#!/bin/sh
printf '%s\n' "$*" >> ` + shellQuote(callsFile) + `
case " $* " in
  *" -decoders "*)
    printf ' V....D vvc                  VVC\n'
    exit 0 ;;
esac
exit 99
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	l := &Launcher{
		Out: io.Discard, Err: io.Discard,
		LookPath: func(string) (string, error) { return script, nil },
	}
	out := filepath.Join(dir, "out.mp4")
	_, err := l.Transcode(context.Background(), "https://media.invalid/bvc2.mp4", "", strings.Repeat("aa", 16), out, 0)
	if !errors.Is(err, ErrCodecUnsupported) {
		t.Fatalf("err = %v, want ErrCodecUnsupported", err)
	}
	raw, err := os.ReadFile(callsFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "media.invalid") {
		t.Fatalf("stream fetch was attempted despite missing bvc2 decoder:\n%s", string(raw))
	}
}

func TestDecryptWrapsCodecNoneAsErrCodecUnsupported(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "ffmpeg")
	body := `#!/bin/sh
echo '[mp4 @ 0x1] Could not find tag for codec none in stream #0, codec not currently supported in container' >&2
exit 1
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	l := &Launcher{
		Out: io.Discard, Err: io.Discard,
		LookPath: func(string) (string, error) { return script, nil },
	}
	_, err := l.Decrypt(context.Background(), "https://media.invalid/bvc2.mp4", "", strings.Repeat("aa", 16), filepath.Join(dir, "out.mp4"), 0)
	if !errors.Is(err, ErrCodecUnsupported) {
		t.Fatalf("err = %v, want ErrCodecUnsupported", err)
	}
}

func TestDecryptFallsBackToTranscodeOnCodecBVC2(t *testing.T) {
	dir := t.TempDir()
	callsFile := filepath.Join(dir, "calls.log")
	script := filepath.Join(dir, "ffmpeg")
	body := `#!/bin/sh
printf '%s\n' "$*" >> ` + shellQuote(callsFile) + `
case " $* " in
  *" -decoders "*)
    printf ' V....D bvc2                 BVC2\n'
    exit 0 ;;
  *" -f lavfi "*)
    exit 0 ;;
  *" -c copy -movflags "*)
    echo '[mp4 @ 0x1] Could not find tag for codec bvc2 in stream #0' >&2
    exit 1 ;;
esac
for last; do :; done
printf 'transcoded-fallback' > "$last"
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	l := &Launcher{
		Out: io.Discard, Err: io.Discard,
		LookPath: func(string) (string, error) { return script, nil },
	}
	out := filepath.Join(dir, "out.mp4")
	n, err := l.Decrypt(context.Background(), "https://media.invalid/bvc2.mp4", "", strings.Repeat("aa", 16), out, 0)
	if err != nil {
		t.Fatal(err)
	}
	if n != int64(len("transcoded-fallback")) {
		t.Fatalf("written = %d", n)
	}
}

func TestSaveRejectsTruncatedHTTPBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("short"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
			}
		}
	}))
	t.Cleanup(server.Close)

	l := New()
	out := filepath.Join(t.TempDir(), "truncated.mp4")
	if _, err := l.Save(context.Background(), server.URL+"/episode.mp4", out); err == nil {
		t.Fatal("accepted truncated HTTP body")
	}
	if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("truncated file left behind: %v", err)
	}
}

func TestDecryptAndTranscodeFailOnStderrWithZeroExit(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "ffmpeg")
	body := `#!/bin/sh
case " $* " in
  *" -decoders "*)
    printf ' V....D bvc2                 BVC2\n'
    exit 0 ;;
  *" -f lavfi "*)
    exit 0 ;;
esac
for last; do :; done
printf 'partial' > "$last"
echo '[http @ 0x1] Stream ends prematurely at 4096, should be 8192' >&2
exit 0
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	l := &Launcher{
		Out: io.Discard, Err: io.Discard,
		LookPath: func(string) (string, error) { return script, nil },
	}
	key := strings.Repeat("aa", 16)
	outDecrypt := filepath.Join(dir, "decrypt.mp4")
	if _, err := l.Decrypt(context.Background(), "https://media.invalid/ep.mp4", "", key, outDecrypt, 0); err == nil || !strings.Contains(err.Error(), "Stream ends prematurely") {
		t.Fatalf("Decrypt err = %v, want Stream ends prematurely", err)
	}
	if _, err := os.Stat(outDecrypt); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Decrypt left truncated file behind: %v", err)
	}
	outTranscode := filepath.Join(dir, "transcode.mp4")
	if _, err := l.Transcode(context.Background(), "https://media.invalid/bvc2.mp4", "", key, outTranscode, 0); err == nil || !strings.Contains(err.Error(), "Stream ends prematurely") {
		t.Fatalf("Transcode err = %v, want Stream ends prematurely", err)
	}
	if _, err := os.Stat(outTranscode); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Transcode left truncated file behind: %v", err)
	}
}

func TestDecryptRejectsTruncatedHTTPStream(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not installed")
	}
	src := filepath.Join(t.TempDir(), "src.mp4")
	cmd := exec.Command("ffmpeg", "-v", "error", "-nostdin",
		"-f", "lavfi", "-i", "testsrc=s=32x32:r=10:d=4",
		"-f", "lavfi", "-i", "sine=d=4",
		"-c:v", "mpeg4", "-c:a", "aac", "-movflags", "+faststart", src)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create fixture: %v: %s", err, out)
	}
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	cut := len(data) * 7 / 10
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var start int
		if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
			if off, _, _ := strings.Cut(strings.TrimPrefix(rng, "bytes="), "-"); off != "" {
				_, _ = fmt.Sscanf(off, "%d", &start)
			}
		}
		if start >= cut {
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
					return
				}
			}
			http.Error(w, "eof", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Accept-Ranges", "bytes")
		if r.Header.Get("Range") != "" {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(data)-1, len(data)))
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)-start))
			w.WriteHeader(http.StatusPartialContent)
		} else {
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
			w.WriteHeader(http.StatusOK)
		}
		_, _ = w.Write(data[start:cut])
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
			}
		}
	}))
	t.Cleanup(server.Close)

	out := filepath.Join(t.TempDir(), "out.mp4")
	l := New()
	if _, err := l.Decrypt(context.Background(), server.URL+"/src.mp4", "", strings.Repeat("00", 16), out, 0); err == nil {
		t.Fatal("Decrypt accepted truncated HTTP stream")
	}
	if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("truncated output file left behind: %v", err)
	}
}

func TestCheckEpisode(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	dir := t.TempDir()
	makeClip := func(name, seconds string) string {
		p := filepath.Join(dir, name)
		cmd := exec.Command("ffmpeg", "-v", "error", "-nostdin",
			"-f", "lavfi", "-i", "color=c=blue:s=32x32:r=2:d="+seconds,
			"-f", "lavfi", "-i", "sine=d="+seconds,
			"-c:v", "mpeg4", "-c:a", "aac", p)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("create %s: %v: %s", name, err, out)
		}
		return p
	}
	clip2 := makeClip("two.mp4", "2")
	clip1 := makeClip("one.mp4", "1")
	audioOnly := filepath.Join(dir, "audio.mp4")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-nostdin", "-f", "lavfi", "-i", "sine=d=2", "-c:a", "aac", audioOnly).CombinedOutput(); err != nil {
		t.Fatalf("create audioOnly: %v: %s", err, out)
	}

	l := New()
	for _, expected := range []time.Duration{0, 2 * time.Second, 3 * time.Second} {
		if err := l.CheckEpisode(context.Background(), clip2, expected); err != nil {
			t.Fatalf("CheckEpisode(2s, %s) = %v", expected, err)
		}
	}
	if err := l.CheckEpisode(context.Background(), clip1, 4*time.Second); err == nil || !strings.Contains(err.Error(), "video duration 1s, shorter than catalog duration 4s") {
		t.Fatalf("CheckEpisode(1s, 4s) = %v", err)
	}
	if err := l.CheckEpisode(context.Background(), audioOnly, 2*time.Second); err == nil || !strings.Contains(err.Error(), "no video stream found") {
		t.Fatalf("CheckEpisode(audioOnly) = %v", err)
	}
}
