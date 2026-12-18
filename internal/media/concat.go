package media

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
)

// EpisodeFile names a local input and its catalog duration, when known.
type EpisodeFile struct {
	Name             string
	ExpectedDuration time.Duration
}

// audioBitrate is the AAC-LC rate of the merged audio track: three times the
// roughly 64 kb/s Hongguo serves, so the one re-encode adds little loss.
const audioBitrate = "192k"

// Concat joins the episodes, in the order given, into one new MP4.
//
// Video is copied, so every episode must have the same stream layout and
// identical video streams. Audio is decoded episode by episode and encoded
// once. Copying AAC packets across a join is not gapless: every episode opens
// with encoder priming that only its own edit list hides, so a copied join
// replays that priming, and a series can mix HE-AACv2 and AAC-LC episodes,
// whose packets cannot share one track. Each episode spans exactly its video
// duration on the merged timeline, its audio trimmed or padded to match, so
// frames stay evenly spaced across joins and the sound stays in sync.
//
// One ffmpeg process per episode decodes its audio and streams raw samples
// into the process that writes the file, so no command line grows with the
// number of episodes (Windows caps one at 32,767 characters).
func Concat(ctx context.Context, dir string, episodes []EpisodeFile, output string) error {
	return concat(ctx, dir, episodes, output, false)
}

// ConcatVerified is Concat for a merged file that will replace its episodes.
// It refuses episodes with streams the merge drops, and checks the new file
// against the episodes before publishing it, so a merged file on disk has
// passed that check even if an earlier run was interrupted.
func ConcatVerified(ctx context.Context, dir string, episodes []EpisodeFile, output string) error {
	return concat(ctx, dir, episodes, output, true)
}

func concat(ctx context.Context, dir string, episodes []EpisodeFile, output string, verify bool) error {
	if len(episodes) == 0 {
		return errors.New("no episodes to merge")
	}
	if _, err := os.Lstat(output); err == nil {
		return fmt.Errorf("%s: %w", output, os.ErrExist)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	probes, err := probeEpisodes(ctx, dir, episodes)
	if err != nil {
		return err
	}
	if verify {
		if err := keptStreamsOnly(output, episodes[0].Name, probes[0]); err != nil {
			return err
		}
	}
	format, err := mergedAudio(episodes[0].Name, probes[0])
	if err != nil {
		return err
	}
	abs, err := filepath.Abs(output)
	if err != nil {
		return err
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}

	// The concat demuxer places each episode's video at the sum of the earlier
	// durations. Its default is the container duration, which counts the
	// longer audio track and leaves a pause on the last frame before each
	// join; the video duration keeps the frame spacing even. The in point is
	// the first video timestamp, so the audio priming before it does not
	// shift the video within its slot. Standard input carries the audio, so
	// the list goes in a file, with absolute paths since relative ones would
	// resolve against the list's directory.
	var manifest strings.Builder
	for i, episode := range episodes {
		path := strings.ReplaceAll(filepath.Join(absDir, episode.Name), "'", `'\''`)
		fmt.Fprintf(&manifest, "file 'file:%s'\ninpoint %s\nduration %s\n",
			path, seconds(probes[i].videoStart), seconds(probes[i].videoDuration))
	}
	list, err := os.CreateTemp(filepath.Dir(abs), ".ohg-merge-*.ffconcat")
	if err != nil {
		return err
	}
	defer os.Remove(list.Name())
	if _, err := list.WriteString(manifest.String()); err != nil {
		list.Close()
		return err
	}
	if err := list.Close(); err != nil {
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

	// auto_convert would rewrite H.264 packets to Annex B with parameter sets
	// added; every episode has the same decoder configuration or, as hev1,
	// carries its own in its packets, checked above, so packets are copied
	// untouched.
	args := []string{"-v", "error", "-nostdin", "-y", "-copyts",
		"-f", "concat", "-safe", "0", "-auto_convert", "0", "-protocol_whitelist", "file", "-i", list.Name()}
	var pcm, feed *os.File
	if format != nil {
		if pcm, feed, err = os.Pipe(); err != nil {
			return err
		}
		args = append(args, "-f", "f32le", "-ar", strconv.FormatInt(format.rate, 10),
			"-ac", strconv.Itoa(format.channels), "-i", "pipe:0")
	}
	args = append(args, "-map", "0:v:0", "-c:v", "copy")
	// The merged track keeps the episodes' tag: under hvc1 a player may
	// ignore the in-band parameter sets that hev1 episodes switch with.
	if slices.ContainsFunc(probes[0].streams, hev1Video) {
		args = append(args, "-tag:v", "hev1")
	}
	if format != nil {
		// The audio edit list ends the track at its last fed sample. In the
		// default 1 ms movie timescale that length rounds down, and when the
		// last sample sits just past an AAC frame boundary the demuxer drops
		// the whole frame, so the merge decodes short of the video. Counted
		// in samples, the edit list is exact.
		args = append(args, "-map", "1:a:0", "-c:a", "aac", "-b:a", audioBitrate,
			"-movie_timescale", strconv.FormatInt(format.rate, 10))
	}
	args = append(args, "-abort_on", "empty_output", "-f", "mp4", tmp.Name())
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if pcm != nil {
		cmd.Stdin = pcm
	}
	err = cmd.Start()
	if pcm != nil {
		// The child holds its own copy. Closing ours lets a decoder see a
		// broken pipe, rather than block, if the muxer stops reading.
		pcm.Close()
	}
	if err != nil {
		if feed != nil {
			feed.Close()
		}
		return fmt.Errorf("ffmpeg concat: %w", err)
	}
	var feedErr error
	if feed != nil {
		feedErr = feedAudio(ctx, dir, episodes, probes, *format, feed)
		feed.Close() // end of the audio input
	}
	err = cmd.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// A muxer failure also breaks the decoders' pipe, so its message is the
	// cause and comes first. Some demuxer failures are only reported on
	// stderr after a valid prefix.
	if msg := strings.TrimSpace(stderr.String()); msg != "" {
		return fmt.Errorf("ffmpeg concat: %s", firstLine(msg))
	}
	if err != nil {
		return fmt.Errorf("ffmpeg concat: %w", err)
	}
	if feedErr != nil {
		return feedErr
	}
	if verify {
		if err := verifyMerged(ctx, dir, episodes, probes, tmp.Name(), output); err != nil {
			return err
		}
	}
	return PublishFile(tmp.Name(), abs)
}

// audioFormat is the format of the merged audio track.
type audioFormat struct {
	rate     int64
	channels int
	layout   string
}

// mergedAudio returns the first episode's audio format, which the merge
// resamples every episode to, or nil when the episodes have no audio.
func mergedAudio(name string, first episodeProbe) (*audioFormat, error) {
	audio := slices.IndexFunc(first.streams, func(stream map[string]any) bool { return stream["codec_type"] == "audio" })
	if audio < 0 {
		return nil, nil
	}
	stream := first.streams[audio]
	rate, err := strconv.ParseInt(fmt.Sprint(stream["sample_rate"]), 10, 64)
	channels, _ := stream["channels"].(float64)
	layout, _ := stream["channel_layout"].(string)
	if err != nil || rate <= 0 || channels < 1 || layout == "" {
		return nil, fmt.Errorf("%s: unsupported audio format (sample rate %v, channel layout %q)", name, stream["sample_rate"], layout)
	}
	return &audioFormat{rate: rate, channels: int(channels), layout: layout}, nil
}

// feedAudio decodes each episode's first audio track in turn and writes it
// to w as raw samples, covering exactly the episode's slot on the merged
// timeline. Slot boundaries come from the running total of video durations,
// so rounding to whole samples never accumulates into drift.
func feedAudio(ctx context.Context, dir string, episodes []EpisodeFile, probes []episodeProbe, format audioFormat, w *os.File) error {
	var elapsed time.Duration
	for i, episode := range episodes {
		p := probes[i]
		first := samplesAt(elapsed, format.rate)
		elapsed += p.videoDuration
		count := samplesAt(elapsed, format.rate) - first
		// -copyts keeps the decoded timestamps on the episode's own clock.
		// They are rebased on its first video frame, then aresample pads or
		// trims the start and any gaps to match them.
		filter := fmt.Sprintf("asetpts=PTS-(%s)/TB,aresample=%d:async=1:min_hard_comp=0.001:first_pts=0,"+
			"aformat=sample_fmts=flt:channel_layouts=%s,apad=whole_len=%d,atrim=end_sample=%d",
			seconds(p.videoStart), format.rate, format.layout, count, count)
		cmd := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-nostdin", "-copyts",
			"-protocol_whitelist", "file", "-i", "./"+episode.Name,
			"-map", "0:a:0", "-af", filter, "-f", "f32le", "pipe:1")
		cmd.Dir = dir
		cmd.Stdout = w
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		err := cmd.Run()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return fmt.Errorf("ffmpeg concat: decode audio of %s: %s", episode.Name, firstLine(msg))
		}
		if err != nil {
			return fmt.Errorf("ffmpeg concat: decode audio of %s: %w", episode.Name, err)
		}
	}
	return nil
}

// samplesAt is the audio sample index at offset t on the merged timeline.
func samplesAt(t time.Duration, rate int64) int64 {
	return (t.Microseconds()*rate + 500_000) / 1_000_000
}

// seconds formats d for the concat list and filter expressions, which read
// microseconds.
func seconds(d time.Duration) string {
	return strconv.FormatFloat(d.Seconds(), 'f', 6, 64)
}

// ErrStreamMismatch reports that episodes have incompatible non-audio streams
// and cannot be stream-copied into one track without re-encoding.
var ErrStreamMismatch = errors.New("their stream formats differ")

// ValidateEpisodes probes every episode to ensure it is readable and its
// video duration satisfies ExpectedDuration, without requiring uniform
// stream formats across episodes.
func ValidateEpisodes(ctx context.Context, dir string, episodes []EpisodeFile) error {
	_, err := probeAllEpisodes(ctx, dir, episodes)
	return err
}

func probeAllEpisodes(ctx context.Context, dir string, episodes []EpisodeFile) ([]episodeProbe, error) {
	probes := make([]episodeProbe, len(episodes))
	for i, episode := range episodes {
		name := episode.Name
		if !filepath.IsLocal(name) || filepath.Base(name) != name || name == "." || strings.ContainsAny(name, "\r\n\x00") {
			return nil, fmt.Errorf("invalid episode filename %q", name)
		}
		var err error
		if probes[i], err = probeEpisode(ctx, dir, episode); err != nil {
			return nil, err
		}
	}
	return probes, nil
}

// probeEpisodes probes every episode first, so a corrupt or truncated file is
// reported before a stream-format mismatch, then checks that their video can
// be copied into one track.
func probeEpisodes(ctx context.Context, dir string, episodes []EpisodeFile) ([]episodeProbe, error) {
	probes, err := probeAllEpisodes(ctx, dir, episodes)
	if err != nil {
		return nil, err
	}
	switched := false
	for i := 1; i < len(episodes); i++ {
		if sameExceptAudio(probes[0].streams, probes[i].streams, false) {
			continue
		}
		if !sameExceptAudio(probes[0].streams, probes[i].streams, true) {
			return nil, fmt.Errorf("cannot stream-copy %s and %s: %w", episodes[0].Name, episodes[i].Name, ErrStreamMismatch)
		}
		switched = true
	}
	// The tag only allows parameter sets in the samples. Once the decoder
	// switches configuration, every later episode, including one alike to
	// the first, must bring its own, or its pictures decode against another
	// episode's while the packet-level verification still passes.
	if switched {
		for _, episode := range episodes {
			ok, err := firstPacketHasSPS(ctx, dir, episode.Name)
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, fmt.Errorf("cannot stream-copy %s and %s: %s carries no in-band parameter sets: %w",
					episodes[0].Name, episode.Name, episode.Name, ErrStreamMismatch)
			}
		}
	}
	return probes, nil
}

// firstPacketHasSPS reports whether the first video packet of an episode
// carries an SPS ahead of its picture.
func firstPacketHasSPS(ctx context.Context, dir, name string) (bool, error) {
	cmd := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-v", "trace", "-protocol_whitelist", "file",
		"-i", "./"+name, "-map", "0:v:0", "-c", "copy", "-bsf:v", "trace_headers", "-frames:v", "1", "-f", "null", "-")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return false, fmt.Errorf("ffmpeg trace_headers %s: %w", name, err)
	}
	// trace_headers prints the extradata first, then "Packet:" and the
	// packet's NAL units.
	inPacket := false
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.Contains(line, "[trace_headers") {
			continue
		}
		if strings.Contains(line, "Packet:") {
			inPacket = true
		} else if inPacket && strings.Contains(line, "33(SPS)") {
			return true, nil
		}
	}
	return false, nil
}

// sameExceptAudio reports whether a and b have the same stream layout and
// identical non-audio streams. With switchable set, two HEVC streams tagged
// hev1 may differ in their decoder configuration: hev1 allows parameter sets
// in the samples, and scripts/normalize-episodes.sh repeats each episode's
// own before every IRAP picture, so the decoder switches to them at the
// episode's first picture whatever the merged track's sample entry holds.
// The caller checks that the parameter sets are really there.
func sameExceptAudio(a, b []map[string]any, switchable bool) bool {
	return slices.EqualFunc(a, b, func(x, y map[string]any) bool {
		if x["codec_type"] == "audio" {
			return y["codec_type"] == "audio"
		}
		if switchable && hev1Video(x) && hev1Video(y) {
			x, y = maps.Clone(x), maps.Clone(y)
			delete(x, "extradata_hash")
			delete(y, "extradata_hash")
		}
		return reflect.DeepEqual(x, y)
	})
}

// hev1Video reports whether a probed stream is HEVC video tagged hev1.
func hev1Video(stream map[string]any) bool {
	return stream["codec_type"] == "video" && stream["codec_name"] == "hevc" && stream["codec_tag_string"] == "hev1"
}

type episodeProbe struct {
	// streams describes the format of every stream, without timing.
	streams       []map[string]any
	videoStart    time.Duration
	videoDuration time.Duration
}

// probeEpisode checks the mapped video track. A preview can have matching
// codecs and a full-length audio track, so the container duration is insufficient.
func probeEpisode(ctx context.Context, dir string, episode EpisodeFile) (episodeProbe, error) {
	probe := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-protocol_whitelist", "file",
		"-show_data_hash", "sha256",
		"-show_entries", "stream=codec_type,codec_name,profile,codec_tag_string,width,height,pix_fmt,time_base,sample_rate,channels,channel_layout,start_time,duration,extradata_hash",
		"-of", "json", "-i", "./"+episode.Name)
	probe.Dir = dir
	data, err := probe.CombinedOutput()
	if err != nil {
		return episodeProbe{}, fmt.Errorf("ffprobe %s: %w %s", episode.Name, err, strings.TrimSpace(string(data)))
	}
	var info struct {
		Streams []map[string]any `json:"streams"`
	}
	if err := json.Unmarshal(data, &info); err != nil {
		return episodeProbe{}, fmt.Errorf("ffprobe %s: %w", episode.Name, err)
	}
	video := slices.IndexFunc(info.Streams, func(stream map[string]any) bool { return stream["codec_type"] == "video" })
	if video < 0 {
		return episodeProbe{}, fmt.Errorf("ffprobe %s: no video stream found", episode.Name)
	}
	raw, _ := info.Streams[video]["duration"].(string)
	duration, err := checkVideoDuration(raw, episode.ExpectedDuration)
	if err != nil {
		return episodeProbe{}, fmt.Errorf("%s: %w", episode.Name, err)
	}
	raw, _ = info.Streams[video]["start_time"].(string)
	start, err := time.ParseDuration(raw + "s")
	if err != nil {
		return episodeProbe{}, fmt.Errorf("%s: video start time unavailable", episode.Name)
	}
	for _, stream := range info.Streams {
		delete(stream, "duration")
		delete(stream, "start_time")
	}
	return episodeProbe{streams: info.Streams, videoStart: start, videoDuration: duration}, nil
}

func checkVideoDuration(raw string, expected time.Duration) (time.Duration, error) {
	duration, err := time.ParseDuration(raw + "s")
	if err != nil || duration <= 0 {
		if expected > 0 {
			return 0, fmt.Errorf("video duration unavailable, catalog duration %s", expected)
		}
		return 0, errors.New("video duration unavailable")
	}
	// The catalog gives whole seconds.
	if expected > 0 && expected-duration > time.Second {
		return 0, fmt.Errorf("video duration %s, shorter than catalog duration %s", duration, expected)
	}
	return duration, nil
}
