#!/usr/bin/env bash
# Re-encode a download directory's episodes to one video format on the GPU,
# so `ohg download` can merge them.
#
# Usage: reencode-episodes.sh <download-dir>
#
# A merge copies video packets, so every episode needs the same frame size
# and decoder configuration. A series is sometimes served from two masters
# (e.g. 1080x1920 and 1080x1922) and the merge stops with "cannot stream-copy
# ...: their stream formats differ". Re-encoding only the odd episodes does
# not help: no other encoder reproduces the original parameter sets, so this
# re-encodes the video of every 第N集.mp4 in the directory with hevc_nvenc and
# one set of settings. Audio and other streams are copied (the merge
# re-encodes audio anyway). Then re-run the same download command to merge.
#
# Every episode gets the most common frame size in the directory. Others are
# scaled, keeping their aspect ratio, until they cover it, then
# center-cropped: a 1080x1922 episode loses its bottom 2 rows and is not
# rescaled.
#
# The encoder also writes the frame rate and color tags into the parameter
# sets, and masters can differ in both (e.g. 25 and 30 fps, or one episode
# without color tags). Every episode gets the color tags and header frame rate
# of one episode of the most common size. Only the header changes: timestamps
# are copied, so a 30 fps episode keeps all its frames and still plays at 30.
#
# An original moves to <download-dir>/originals/ only after its re-encode is
# complete and has the same frame and packet counts and video duration. An
# episode whose original is already there is skipped, so an interrupted run
# resumes; one left only in originals/ was merged and deleted since, and is
# skipped too. Delete originals/ once the merged file looks right;
# download-series.sh does so itself after its merge.
#
# Environment:
#   CQ    NVENC constant quality; lower is better and larger (default 24)
#   JOBS  episodes encoded at once (default 3)
#   SIZE  target WxH instead of the most common size, e.g. 1080x1920
set -uo pipefail

if [ $# -ne 1 ] || [ ! -d "$1" ]; then
    awk 'NR == 1 { next } /^#/ { sub(/^# ?/, ""); print; next } { exit }' "$0"
    exit 2
fi
dir=${1%/}
orig=$dir/originals
cq=${CQ:-24}
jobs_max=${JOBS:-3}
case $cq in '' | *[!0-9]*) echo "CQ must be a whole number" >&2; exit 2 ;; esac
case $jobs_max in '' | 0 | *[!0-9]*) echo "JOBS must be a positive whole number" >&2; exit 2 ;; esac
for tool in ffmpeg ffprobe; do
    command -v "$tool" >/dev/null || { echo "$tool not found on PATH" >&2; exit 1; }
done
# Fail before touching any episode when there is no usable NVENC device.
if ! err=$(ffmpeg -v error -nostdin -f lavfi -i color=s=256x256:d=0.2 -c:v hevc_nvenc -f null - 2>&1); then
    echo "hevc_nvenc is not usable: ${err%%$'\n'*}" >&2
    exit 1
fi

# Episodes are the 第N集.mp4 files ohg writes. An original in originals/ with
# no episode beside it was re-encoded and merged, and ohg deleted the
# re-encode: it is not one of this run's episodes. Signals cannot split the
# swap, so the only other way there is a kill between its two moves, which
# leaves the checked re-encode in its temp file to finish the swap with.
declare -A seen=()
episodes=()
merged=()
for path in "$dir"/第*集.mp4 "$orig"/第*集.mp4; do
    name=${path##*/}
    [[ -f $path && $name =~ ^第[0-9]+集\.mp4$ && -z ${seen[$name]:-} ]] || continue
    seen[$name]=1
    if [ "$path" = "$orig/$name" ]; then
        if [ ! -f "$dir/.$name.reencode.mp4" ]; then
            merged+=("$name")
            continue
        fi
        mv "$dir/.$name.reencode.mp4" "$dir/$name" || exit 1
        echo "$name: finished an interrupted swap" >&2
    fi
    episodes+=("$name")
done
if [ ${#episodes[@]} -eq 0 ]; then
    echo "no 第N集.mp4 episodes in $dir" >&2
    exit 1
fi
mapfile -t episodes < <(printf '%s\n' "${episodes[@]}" | sort)
# Merged episodes still choose the target, as they did when they were
# re-encoded, so it does not shift with what is left to merge.
mapfile -t sources < <(printf '%s\n' "${episodes[@]}" "${merged[@]}" | sort)

# The file an episode is encoded from, and whether it is already done.
source_of() {
    if [ -f "$orig/$1" ]; then echo "$orig/$1"; else echo "$dir/$1"; fi
}
is_done() {
    [ -f "$orig/$1" ] && [ -f "$dir/$1" ]
}

# The fields the merge compares, from internal/media/concat.go.
video_signature() {
    ffprobe -v error -show_data_hash sha256 -select_streams v:0 \
        -show_entries stream=codec_name,profile,codec_tag_string,width,height,pix_fmt,time_base,extradata_hash \
        -of csv=p=0 "$1"
}

declare -A signature=()
for name in "${episodes[@]}"; do
    [ -f "$dir/$name" ] || continue
    signature[$name]=$(video_signature "$dir/$name") || { echo "ffprobe failed on $dir/$name" >&2; exit 1; }
done
if [ ${#signature[@]} -eq ${#episodes[@]} ] && [ "$(printf '%s\n' "${signature[@]}" | sort -u | wc -l)" -eq 1 ]; then
    echo "all ${#episodes[@]} episodes already share one video format; nothing to re-encode" >&2
    exit 0
fi

# Target size, timescale, frame rate and color tags come from the most common
# source size, so they stay the same however many episodes a resumed run has
# left.
probe_source() {
    # ffprobe prints fields in its own order, not the order asked for.
    ffprobe -v error -select_streams v:0 \
        -show_entries stream=width,height,time_base,color_primaries,color_transfer,color_space,color_range,r_frame_rate \
        -of default=noprint_wrappers=1 "$1" |
        awk -F= '{ v[$1] = $2 } END {
            if (v["width"] == "" || v["height"] == "" || v["time_base"] !~ /^1\/[0-9]+$/) exit 1
            print v["width"] "," v["height"] "," v["time_base"] "," v["color_primaries"] "," \
                v["color_transfer"] "," v["color_space"] "," v["color_range"] "," v["r_frame_rate"] }'
}
declare -A source_info=()
for name in "${sources[@]}"; do
    source_info[$name]=$(probe_source "$(source_of "$name")") || { echo "ffprobe failed on $name" >&2; exit 1; }
done
sizes=$(for name in "${sources[@]}"; do IFS=, read -r w h _ <<<"${source_info[$name]}"; echo "${w}x$h"; done | sort | uniq -c | sort -k1,1nr -k2)
echo "source frame sizes:" >&2
sed 's/^/  /' <<<"$sizes" >&2
size=${SIZE:-$(awk 'NR == 1 { print $2 }' <<<"$sizes")}
if [[ ! $size =~ ^[0-9]+x[0-9]+$ ]]; then
    echo "SIZE must look like 1080x1920" >&2
    exit 2
fi
width=${size%x*} height=${size#*x}
reference=
for name in "${sources[@]}"; do
    IFS=, read -r w h _ <<<"${source_info[$name]}"
    if [ "${w}x$h" = "$size" ]; then reference=$name; break; fi
done
[ -n "$reference" ] || reference=${sources[0]}
IFS=, read -r _ _ time_base _ _ _ _ frame_rate <<<"${source_info[$reference]}"
timescale=${time_base#*/}
# NVENC writes each episode's own frame rate into the VUI, so episodes from a
# 25 and a 30 fps master get different parameter sets. hevc_metadata rewrites
# the VPS and VUI timing of every episode to the reference's rate; it adds VPS
# timing NVENC leaves out, so it must run on every episode, not only the odd
# ones. Decoding and the MP4 timestamps do not use these fields.
if [[ ! $frame_rate =~ ^[1-9][0-9]*/[1-9][0-9]*$ ]]; then
    echo "cannot read the frame rate of $reference (got '$frame_rate')" >&2
    exit 1
fi
# Explicit tags keep the parameter sets identical across episodes. A tag the
# reference lacks takes the first value another episode has, because an
# output left without it inherits its own source's tag, and two masters can
# tag differently. Only a tag no episode has is left out.
known() { [ -n "$1" ] && [ "$1" != unknown ]; }
color_tag() {
    local field=$1 name value
    for name in "$reference" "${sources[@]}"; do
        value=$(cut -d, -f"$field" <<<"${source_info[$name]}")
        if known "$value"; then
            echo "$value"
            return
        fi
    done
}
# The encoder takes its color tags from the frames: ffmpeg ignores
# -color_primaries and -color_trc when the frames carry their own, even
# unknown ones, so setparams tags the frames instead. Primaries and transfer
# are tags only: nothing here converts them, so every episode is set to the
# target. -colorspace and -color_range make scale convert the matrix and range
# of an episode tagged otherwise; FFmpeg negotiates them through the filter
# graph only from 7.1 on, so older ones may not convert. An episode without a
# matrix or range tag would be converted as if it were BT.601, which shifts its
# colors against the others, so it is tagged with the target's first, as HD
# players assume.
declare -A target=()
for option in 4:color_primaries 5:color_trc 6:colorspace 7:range; do
    target[${option#*:}]=$(color_tag "${option%%:*}")
done
color_args=()
[ -z "${target[colorspace]}" ] || color_args+=(-colorspace "${target[colorspace]}")
[ -z "${target[range]}" ] || color_args+=(-color_range "${target[range]}")
# The setparams filter for an episode's frames, empty when it sets nothing.
tag_filter() {
    local primaries trc space range params=()
    IFS=, read -r _ _ _ primaries trc space range _ <<<"${source_info[$1]}"
    [ -z "${target[color_primaries]}" ] || params+=("color_primaries=${target[color_primaries]}")
    [ -z "${target[color_trc]}" ] || params+=("color_trc=${target[color_trc]}")
    if [ -n "${target[colorspace]}" ] && ! known "$space"; then
        params+=("colorspace=${target[colorspace]}")
    fi
    if [ -n "${target[range]}" ] && ! known "$range"; then
        params+=("range=${target[range]}")
    fi
    [ ${#params[@]} -eq 0 ] || (IFS=:; echo "setparams=${params[*]},")
}

pending=()
for name in "${episodes[@]}"; do
    is_done "$name" || pending+=("$name")
done
echo "target ${width}x$height, $frame_rate fps in the header, hevc_nvenc CQ $cq; ${#pending[@]} of ${#episodes[@]} episodes to re-encode, $jobs_max at a time" >&2

# Frame and packet counts per stream, and the video duration, of a file.
stream_counts() {
    ffprobe -v error -show_entries stream=codec_type,nb_frames -of csv=p=0 "$1"
}
video_duration() {
    ffprobe -v error -select_streams v:0 -show_entries stream=duration -of csv=p=0 "$1"
}

# Runs as a background job of its own. ffmpeg runs in the background of that
# job, so a signal interrupts the wait: ffmpeg finishes writing its output
# after a signal, and is waited for so it never outlives the script or writes
# on after its temp file is removed. INT needs its own trap here: this job
# inherits the script's INT trap reset to the default, which would kill the
# job on Ctrl-C and leave ffmpeg behind.
encode_one() {
    local name=$1 src tmp want got ff=
    src=$(source_of "$name")
    tmp=$dir/.$name.reencode.mp4
    trap 'kill -TERM "$ff" 2>/dev/null; wait "$ff" 2>/dev/null; rm -f "$tmp"; exit 130' INT TERM
    # Passthrough keeps every source frame and timestamp; the default for MP4
    # would duplicate or drop frames to force a constant rate. The edit list
    # counts in the movie timescale, by default milliseconds: when a frame is
    # not a whole number of target ticks (25 fps at 1/15360), it can come out
    # 1 ms short and fail the duration check below. The track's own timescale
    # keeps it exact.
    ffmpeg -v error -nostdin -y -i "$src" \
        -map 0:v:0 -map '0:a?' -map '0:s?' -map_metadata 0 -c copy \
        -vf "$(tag_filter "$name")scale=$width:$height:force_original_aspect_ratio=increase:force_divisible_by=2,crop=$width:$height,setsar=1,format=yuv420p" \
        -fps_mode passthrough \
        -c:v hevc_nvenc -preset p7 -tune hq -rc vbr -cq "$cq" -b:v 0 -multipass fullres \
        -rc-lookahead 32 -spatial-aq 1 -temporal-aq 1 -bf 3 -b_ref_mode middle \
        "${color_args[@]}" -bsf:v "hevc_metadata=tick_rate=$frame_rate" \
        -tag:v hvc1 -video_track_timescale "$timescale" -movie_timescale "$timescale" \
        -f mp4 "$tmp" &
    ff=$!
    if ! wait "$ff"; then
        rm -f "$tmp"
        echo "$name: ffmpeg failed" >&2
        return 1
    fi
    want=$(stream_counts "$src") got=$(stream_counts "$tmp")
    if [ "$want" != "$got" ]; then
        rm -f "$tmp"
        echo "$name: frame counts changed (source: ${want//$'\n'/ }; re-encode: ${got//$'\n'/ })" >&2
        return 1
    fi
    want=$(video_duration "$src") got=$(video_duration "$tmp")
    if ! awk -v a="$want" -v b="$got" 'BEGIN { d = a - b; exit !(a != "" && b != "" && d <= 0.001 && d >= -0.001) }'; then
        rm -f "$tmp"
        echo "$name: video duration changed from ${want}s to ${got}s" >&2
        return 1
    fi
    # A signal now would leave the original moved away and the re-encode not
    # in place, which the next run would read as merged, so finish the swap.
    trap '' INT TERM
    mkdir -p "$orig" && mv "$dir/$name" "$orig/$name" || { rm -f "$tmp"; return 1; }
    mv "$tmp" "$dir/$name"
}

declare -A running=()
failed=()
done_count=0
on_signal() {
    for pid in "${!running[@]}"; do
        kill -TERM "$pid" 2>/dev/null
    done
    wait
    rm -f "$dir"/.第*集.mp4.reencode.mp4
    echo "interrupted; re-run to resume" >&2
    exit 130
}
trap on_signal INT TERM

reap() {
    local pid rc
    wait -n -p pid "${!running[@]}"
    rc=$?
    done_count=$((done_count + 1))
    if [ $rc -eq 0 ]; then
        echo "[$done_count/${#pending[@]}] ${running[$pid]}" >&2
    else
        failed+=("${running[$pid]}")
        echo "[$done_count/${#pending[@]}] ${running[$pid]} FAILED" >&2
    fi
    unset "running[$pid]"
}

start=$SECONDS
for name in "${pending[@]}"; do
    [ ${#running[@]} -lt "$jobs_max" ] || reap
    encode_one "$name" &
    running[$!]=$name
done
while [ ${#running[@]} -gt 0 ]; do
    reap
done
echo "re-encoded $((${#pending[@]} - ${#failed[@]})) episode(s) in $((SECONDS - start))s" >&2

if [ ${#failed[@]} -gt 0 ]; then
    echo "failed: ${failed[*]}; re-run to retry them" >&2
    exit 1
fi
declare -A formats=()
for name in "${episodes[@]}"; do
    format=$(video_signature "$dir/$name")
    formats[$format]+=" ${name%.mp4}"
done
if [ ${#formats[@]} -ne 1 ]; then
    echo "the episodes still have ${#formats[@]} video formats; the merge will refuse them:" >&2
    for format in "${!formats[@]}"; do
        read -ra names <<<"${formats[$format]}"
        echo "  ${#names[@]}: ${names[*]:0:8}$([ ${#names[@]} -le 8 ] || echo ' ...')" >&2
    done
    exit 1
fi
echo "all ${#episodes[@]} episodes now share one video format; re-run the download to merge them." >&2
echo "originals are in $orig; delete them once the merged file looks right." >&2
