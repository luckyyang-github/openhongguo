package media

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"
)

// EpisodeFile names a local input and its catalog duration, when known.
type EpisodeFile struct {
	Name             string
	ExpectedDuration time.Duration
}

// Concat copies the episodes in playback order into one new MP4.
func Concat(ctx context.Context, dir string, episodes []EpisodeFile, output string) error {
	if len(episodes) == 0 {
		return errors.New("no episodes to merge")
	}
	if _, err := os.Lstat(output); err == nil {
		return fmt.Errorf("%s: %w", output, os.ErrExist)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var manifest strings.Builder
	var firstStreams []map[string]any
	for _, episode := range episodes {
		name := episode.Name
		if !filepath.IsLocal(name) || filepath.Base(name) != name || name == "." || strings.ContainsAny(name, "\r\n\x00") {
			return fmt.Errorf("invalid episode filename %q", name)
		}
		streams, err := probeEpisode(ctx, dir, episode)
		if err != nil {
			return err
		}
		if firstStreams == nil {
			firstStreams = streams
		} else if !reflect.DeepEqual(firstStreams, streams) {
			return fmt.Errorf("cannot stream-copy %s and %s: their stream formats differ", episodes[0].Name, name)
		}
		// A manifest on stdin needs an explicit file protocol for local inputs.
		fmt.Fprintf(&manifest, "file 'file:./%s'\n", strings.ReplaceAll(name, "'", `'\''`))
	}

	abs, err := filepath.Abs(output)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(abs), ".ohg-merge-*.mp4")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Close(); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-nostdin", "-y",
		"-f", "concat", "-safe", "0", "-protocol_whitelist", "pipe,file", "-i", "pipe:0",
		"-map", "0:v:0", "-map", "0:a?", "-c", "copy", "-abort_on", "empty_output", "-f", "mp4", tmp.Name())
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(manifest.String())
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err = cmd.Run()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// Some demuxer failures are only reported on stderr after a valid prefix.
	if msg := strings.TrimSpace(stderr.String()); msg != "" {
		return fmt.Errorf("ffmpeg concat: %s", firstLine(msg))
	}
	if err != nil {
		return fmt.Errorf("ffmpeg concat: %w", err)
	}
	return PublishFile(tmp.Name(), abs)
}

// probeEpisode checks the mapped video track. A preview can have matching
// codecs and a full-length audio track, so the container duration is insufficient.
func probeEpisode(ctx context.Context, dir string, episode EpisodeFile) ([]map[string]any, error) {
	probe := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-protocol_whitelist", "file",
		"-show_data_hash", "sha256",
		"-show_entries", "stream=codec_type,codec_name,codec_tag_string,width,height,pix_fmt,time_base,sample_rate,channels,channel_layout,duration,extradata_hash",
		"-of", "json", "-i", "./"+episode.Name)
	probe.Dir = dir
	data, err := probe.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("ffprobe %s: %w %s", episode.Name, err, strings.TrimSpace(string(data)))
	}
	var info struct {
		Streams []map[string]any `json:"streams"`
	}
	if err := json.Unmarshal(data, &info); err != nil {
		return nil, fmt.Errorf("ffprobe %s: %w", episode.Name, err)
	}
	video := slices.IndexFunc(info.Streams, func(stream map[string]any) bool { return stream["codec_type"] == "video" })
	if video < 0 {
		return nil, fmt.Errorf("ffprobe %s: no video stream found", episode.Name)
	}
	if expected := episode.ExpectedDuration; expected > 0 {
		raw, _ := info.Streams[video]["duration"].(string)
		duration, err := time.ParseDuration(raw + "s")
		if err != nil || duration <= 0 {
			return nil, fmt.Errorf("%s: video duration unavailable, catalog duration %s", episode.Name, expected)
		}
		// The catalog gives whole seconds.
		if expected-duration > time.Second {
			return nil, fmt.Errorf("%s: video duration %s, shorter than catalog duration %s", episode.Name, duration, expected)
		}
	}
	for _, stream := range info.Streams {
		delete(stream, "duration")
	}
	return info.Streams, nil
}
