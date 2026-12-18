package media

import (
	"context"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// box builds an MP4 box with a 32-bit size; size overrides it when non-nil.
func box(typ string, payload int, size *uint32) []byte {
	b := make([]byte, 8+payload)
	n := uint32(len(b))
	if size != nil {
		n = *size
	}
	binary.BigEndian.PutUint32(b, n)
	copy(b[4:], typ)
	return b
}

// largeBox builds a box with a 64-bit size (size field 1).
func largeBox(typ string, payload int) []byte {
	b := make([]byte, 16+payload)
	binary.BigEndian.PutUint32(b, 1)
	copy(b[4:], typ)
	binary.BigEndian.PutUint64(b[8:], uint64(len(b)))
	return b
}

func join(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func u32(v uint32) *uint32 { return &v }

func TestCheckMP4Boxes(t *testing.T) {
	ftyp, moov, mdat := box("ftyp", 16, nil), box("moov", 40, nil), box("mdat", 100, nil)
	for _, tc := range []struct {
		name string
		data []byte
		want string // empty: valid
	}{
		{"fast start", join(ftyp, moov, box("free", 0, nil), mdat), ""},
		{"moov last", join(ftyp, mdat, moov), ""},
		{"64-bit mdat size", join(ftyp, moov, largeBox("mdat", 100)), ""},
		{"mdat to end of file", join(ftyp, moov, box("mdat", 100, u32(0))), ""},
		{"mdat cut short", join(ftyp, moov, mdat)[:len(ftyp)+len(moov)+60], `truncated MP4: "mdat" box at offset 72 needs 108 bytes, file has 60`},
		{"moov lost from the end", join(ftyp, mdat, moov[:20]), `truncated MP4: "moov" box`},
		{"no moov", join(ftyp, mdat), "no moov box"},
		{"no mdat", join(ftyp, moov), "no mdat box"},
		{"stray tail", append(join(ftyp, moov, mdat), 0, 0, 0), "3 stray bytes"},
		{"box smaller than its header", join(ftyp, box("moov", 0, u32(4))), "invalid MP4"},
		{"64-bit header cut short", join(ftyp, moov, largeBox("mdat", 0)[:12]), "box header"},
		{"not an MP4", []byte("<html>error</html>"), "truncated MP4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "e.mp4")
			if err := os.WriteFile(path, tc.data, 0o600); err != nil {
				t.Fatal(err)
			}
			err := checkMP4Boxes(path)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("valid file rejected: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want one containing %q", err, tc.want)
			}
		})
	}
}

// A truncated fast-start file still carries a moov with the full duration,
// so only the box walk can tell it from a whole one.
func TestCheckExistingEpisodeCatchesTruncatedFastStartFile(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	dir := t.TempDir()
	whole := filepath.Join(dir, "whole.mp4")
	cmd := exec.Command("ffmpeg", "-v", "error", "-nostdin",
		"-f", "lavfi", "-i", "testsrc=s=32x32:r=10:d=4",
		"-f", "lavfi", "-i", "sine=d=4",
		"-c:v", "mpeg4", "-c:a", "aac", "-movflags", "+faststart", whole)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create fixture: %v: %s", err, out)
	}
	data, err := os.ReadFile(whole)
	if err != nil {
		t.Fatal(err)
	}
	cut := filepath.Join(dir, "cut.mp4")
	if err := os.WriteFile(cut, data[:len(data)*7/10], 0o600); err != nil {
		t.Fatal(err)
	}
	l := New()
	ctx := context.Background()
	if err := l.CheckExistingEpisode(ctx, whole, 4*time.Second); err != nil {
		t.Fatalf("whole file rejected: %v", err)
	}
	if err := l.CheckEpisode(ctx, cut, 4*time.Second); err != nil {
		t.Fatalf("premise: the duration check alone was expected to pass the cut file, got %v", err)
	}
	if err := l.CheckExistingEpisode(ctx, cut, 4*time.Second); err == nil || !strings.Contains(err.Error(), "truncated MP4") {
		t.Fatalf("cut file error = %v, want truncated MP4", err)
	}
	if err := l.CheckExistingEpisode(ctx, whole, 10*time.Second); err == nil || !strings.Contains(err.Error(), "shorter than catalog") {
		t.Fatalf("short whole file error = %v, want the catalog duration check", err)
	}
}
