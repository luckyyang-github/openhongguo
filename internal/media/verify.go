package media

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// verifyMerged checks that the merged file at path, written by Concat from
// episodes and reported as output, can stand in for the episode files: every
// video packet of every episode is there, byte for byte and in order, at the
// time Concat gives it, and the audio decodes without errors to the length of
// the video. It reads every file in full.
func verifyMerged(ctx context.Context, dir string, episodes []EpisodeFile, probes []episodeProbe, path, output string) error {
	if err := keptStreamsOnly(output, episodes[0].Name, probes[0]); err != nil {
		return err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	outDir, outName := filepath.Split(abs)
	got, err := videoPackets(ctx, outDir, outName)
	if err != nil {
		return err
	}
	var elapsed time.Duration
	next := 0
	for i, episode := range episodes {
		want, err := videoPackets(ctx, dir, episode.Name)
		if err != nil {
			return err
		}
		for j, p := range want {
			if next >= len(got) {
				return fmt.Errorf("verify merge %s: video ends before packet %d of %s", output, j+1, episode.Name)
			}
			g := got[next]
			if g.size != p.size || g.hash != p.hash {
				return fmt.Errorf("verify merge %s: video packet %d differs from packet %d of %s", output, next+1, j+1, episode.Name)
			}
			// Concat places each episode's first frame at the sum of the
			// earlier video durations. The mismatch allowed covers rounding
			// to the output's time base.
			at := p.pts - probes[i].videoStart + elapsed
			if d := g.pts - at; d > time.Millisecond || d < -time.Millisecond {
				return fmt.Errorf("verify merge %s: packet %d of %s is at %s, want %s", output, j+1, episode.Name, g.pts, at)
			}
			next++
		}
		elapsed += probes[i].videoDuration
	}
	if next != len(got) {
		return fmt.Errorf("verify merge %s: %d video packets more than the episodes have", output, len(got)-next)
	}

	format, err := mergedAudio(episodes[0].Name, probes[0])
	if err != nil || format == nil {
		return err
	}
	samples, err := decodedSamples(ctx, outDir, outName)
	if err != nil {
		return err
	}
	// The decoder drops the encoder priming before the first sample; padding
	// in the last frame can remain.
	want := samplesAt(elapsed, format.rate)
	if samples < want || samples >= want+1024 {
		return fmt.Errorf("verify merge %s: audio has %d samples, want %d to match the video", output, samples, want)
	}
	return nil
}

// keptStreamsOnly refuses episodes with streams the merge drops: it keeps one
// video and one audio stream, so deleting the episodes would lose any other.
// Concat requires one stream layout for all episodes, so the first stands for
// them all.
func keptStreamsOnly(output, name string, first episodeProbe) error {
	video, audio := 0, 0
	for _, stream := range first.streams {
		switch stream["codec_type"] {
		case "video":
			video++
		case "audio":
			audio++
		}
	}
	if video != 1 || audio > 1 || len(first.streams) != video+audio {
		return fmt.Errorf("verify merge %s: %s has %d streams, but the merge keeps only one video and one audio stream",
			output, name, len(first.streams))
	}
	return nil
}

type videoPacket struct {
	pts  time.Duration
	size int64
	hash string
}

// videoPackets lists the first video track's packets, in file order, with
// their original timestamps and an MD5 hash of their data.
func videoPackets(ctx context.Context, dir, name string) ([]videoPacket, error) {
	cmd := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-nostdin", "-copyts",
		"-protocol_whitelist", "file", "-i", "./"+name, "-map", "0:v:0", "-c", "copy", "-f", "framemd5", "pipe:1")
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if msg := strings.TrimSpace(stderr.String()); msg != "" {
		return nil, fmt.Errorf("verify merge: read %s: %s", name, firstLine(msg))
	}
	if err != nil {
		return nil, fmt.Errorf("verify merge: read %s: %w", name, err)
	}
	var packets []videoPacket
	var num, den int64
	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		line := scanner.Text()
		// "#tb 0: 1/15360" gives the time base of the timestamps.
		if tb, ok := strings.CutPrefix(line, "#tb 0: "); ok {
			n, d, _ := strings.Cut(tb, "/")
			num, _ = strconv.ParseInt(n, 10, 64)
			den, _ = strconv.ParseInt(d, 10, 64)
			continue
		}
		if line == "" || line[0] == '#' {
			continue
		}
		// stream, dts, pts, duration, size, hash
		fields := strings.Split(line, ",")
		if len(fields) != 6 || num <= 0 || den <= 0 {
			return nil, fmt.Errorf("verify merge: read %s: unexpected packet line %q", name, line)
		}
		pts, err1 := strconv.ParseInt(strings.TrimSpace(fields[2]), 10, 64)
		size, err2 := strconv.ParseInt(strings.TrimSpace(fields[4]), 10, 64)
		if err1 != nil || err2 != nil {
			return nil, fmt.Errorf("verify merge: read %s: unexpected packet line %q", name, line)
		}
		packets = append(packets, videoPacket{
			// Float, as pts*1e9 overflows int64 for long files in fine time bases.
			pts:  time.Duration(float64(pts) * float64(num) * float64(time.Second) / float64(den)),
			size: size,
			hash: strings.TrimSpace(fields[5]),
		})
	}
	if len(packets) == 0 {
		return nil, fmt.Errorf("verify merge: read %s: no video packets", name)
	}
	return packets, nil
}

// decodedSamples decodes the first audio track and counts its samples.
func decodedSamples(ctx context.Context, dir, name string) (int64, error) {
	cmd := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-nostdin",
		"-protocol_whitelist", "file", "-i", "./"+name, "-map", "0:a:0", "-ac", "1", "-f", "s16le", "pipe:1")
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return 0, err
	}
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("verify merge: decode audio of %s: %w", name, err)
	}
	n, copyErr := io.Copy(io.Discard, stdout)
	err = cmd.Wait()
	if msg := strings.TrimSpace(stderr.String()); msg != "" {
		return 0, fmt.Errorf("verify merge: decode audio of %s: %s", name, firstLine(msg))
	}
	if err == nil {
		err = copyErr
	}
	if err != nil {
		return 0, fmt.Errorf("verify merge: decode audio of %s: %w", name, err)
	}
	return n / 2, nil
}
