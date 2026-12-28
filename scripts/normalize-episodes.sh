#!/usr/bin/env bash
# Make a download directory's HEVC episodes mergeable without re-encoding,
# so `ohg download` can stream-copy them into one file with no quality loss.
#
# Usage: normalize-episodes.sh <download-dir>
#
# A series served from two masters often differs only in its frame size by a
# few pixels (e.g. 1920x1080 and 1918x1080): both are coded at 1920 wide and
# one crops two columns away in the SPS conformance window. This rewrites
# that window with hevc_metadata so every episode shows the smallest frame
# size in the directory. Only the parameter sets change; every coded picture
# is kept bit for bit.
#
# When the parameter sets still differ after cropping (an episode coded at
# another width, such as 1928 cropped to 1924, or another encoder setting),
# every episode also gets its VPS/SPS/PPS repeated in-band before each IRAP
# picture and is tagged hev1 instead of hvc1. The merge then copies the
# episodes into one hev1 track and the decoder switches parameter sets at
# each episode's first picture. Most players handle hev1; Apple's QuickTime
# and Safari refuse it, which is why the in-band form is only used when the
# parameter sets cannot be made identical.
#
# A decoder that meets a deeper reorder or picture buffer mid-stream
# (FFmpeg's, for one) mistimes the frames around the switch, so the in-band
# form needs every SPS to declare the same picture buffering, reordering and
# latency limits. When the masters' limits differ, the episodes below the
# largest get those limits raised in their VPS and SPS with
# scripts/hevc-limits.py (python3): a bitstream meets any limit above its
# own, so every coded picture is kept and only the decoder's output delay
# grows. Their in-band VPS/SPS/PPS, which must equal the decoder
# configuration's, are dropped first, so hevc_mp4toannexb repeats the raised
# ones before each IRAP picture.
#
# Masters at different frame rates also count time in different MP4 time
# bases (1/12288 s for 24 fps, 1/15360 s for 30 fps), and a merged track has
# only one. Every episode is then rewritten to the least common multiple of
# the timescales (1/61440 s), where each timestamp is still a whole number of
# ticks: no frame moves, and each episode keeps its frame rate.
#
# Each new file is checked before it replaces its episode: same packet count
# per stream, same video start and duration, the same time for every video
# packet when the time base changed, and every decoded frame equal to the
# original's, cropped the same way. The original moves to
# <download-dir>/originals/. An episode is done when its original is there
# and its file already has the target size, tag and time base; anything else
# (such as a re-encode left by reencode-episodes.sh) is rebuilt from the
# original, so an interrupted run resumes. Delete originals/ once the merged
# file looks right; download-series.sh does so itself after its merge.
#
# Exit status: 0 done or nothing to do, 1 error, 2 bad arguments, 3 the
# episodes cannot be made mergeable this way (other codecs, pixel formats or
# stream layouts, time bases without a usable common multiple, sizes more
# than MAX_CROP apart, or, when the in-band form needs limits raised,
# different temporal sub-layer layouts, a picture buffer beyond what an
# episode's level allows, in-band parameter sets other than the decoder
# configuration's, or no python3); nothing was changed then, and
# scripts/reencode-episodes.sh is the fallback.
#
# Environment:
#   JOBS      episodes processed at once (default 4)
#   MAX_CROP  most pixels cropped from either dimension (default 16)
set -uo pipefail

if [ $# -ne 1 ] || [ ! -d "$1" ]; then
    awk 'NR == 1 { next } /^#/ { sub(/^# ?/, ""); print; next } { exit }' "$0"
    exit 2
fi
dir=${1%/}
orig=$dir/originals
limits_tool=$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")/hevc-limits.py
jobs_max=${JOBS:-4}
max_crop=${MAX_CROP:-16}
case $jobs_max in '' | 0 | *[!0-9]*) echo "JOBS must be a positive whole number" >&2; exit 2 ;; esac
case $max_crop in '' | *[!0-9]*) echo "MAX_CROP must be a whole number" >&2; exit 2 ;; esac
for tool in ffmpeg ffprobe; do
    command -v "$tool" >/dev/null || { echo "$tool not found on PATH" >&2; exit 1; }
done
for bsf in hevc_metadata hevc_mp4toannexb trace_headers; do
    ffmpeg -hide_banner -bsfs 2>/dev/null | grep -qx "$bsf" ||
        { echo "ffmpeg lacks the $bsf bitstream filter" >&2; exit 1; }
done

# Episodes and merged-only originals, as in reencode-episodes.sh. A kill
# between the two moves of a swap leaves the checked file in its temp name.
declare -A seen=()
episodes=()
merged=()
for path in "$dir"/第*集.mp4 "$orig"/第*集.mp4; do
    name=${path##*/}
    [[ -f $path && $name =~ ^第[0-9]+集\.mp4$ && -z ${seen[$name]:-} ]] || continue
    seen[$name]=1
    if [ "$path" = "$orig/$name" ]; then
        if [ ! -f "$dir/.$name.normalize.mp4" ]; then
            merged+=("$name")
            continue
        fi
        mv "$dir/.$name.normalize.mp4" "$dir/$name" || exit 1
        echo "$name: finished an interrupted swap" >&2
    fi
    episodes+=("$name")
done
if [ ${#episodes[@]} -eq 0 ]; then
    echo "no 第N集.mp4 episodes in $dir" >&2
    exit 1
fi
mapfile -t episodes < <(printf '%s\n' "${episodes[@]}" | sort)
# Merged episodes still choose the target, so it does not shift with what is
# left to merge.
mapfile -t sources < <(printf '%s\n' "${episodes[@]}" "${merged[@]}" | sort)

source_of() {
    if [ -f "$orig/$1" ]; then echo "$orig/$1"; else echo "$dir/$1"; fi
}

# The video fields the merge compares (internal/media/concat.go) and the
# stream layout, as codec|profile|pix_fmt|time_base|width|height|tag|
# extradata hash|layout. ffprobe prints fields in its own order, hence the
# key=value parsing.
probe_file() {
    ffprobe -v error -show_data_hash sha256 \
        -show_entries stream=codec_type,codec_name,profile,codec_tag_string,width,height,pix_fmt,time_base,extradata_hash \
        -of compact=p=0 "$1" |
        awk -F'|' '{
                split("", v)
                for (i = 1; i <= NF; i++) {
                    eq = index($i, "=")
                    if (eq) v[substr($i, 1, eq - 1)] = substr($i, eq + 1)
                }
                layout = layout (layout == "" ? "" : "+") v["codec_type"]
                if (v["codec_type"] == "video") {
                    n++
                    video = v["codec_name"] "|" v["profile"] "|" v["pix_fmt"] "|" v["time_base"] "|" \
                        v["width"] "|" v["height"] "|" v["codec_tag_string"] "|" v["extradata_hash"]
                }
            }
            END { if (n != 1) exit 1; print video "|" layout }'
}

# Coded size and conformance window, in luma samples, from the SPS that
# trace_headers prints for the extradata, then the SPS's picture buffering
# and reordering limits.
sps_geometry() {
    ffmpeg -nostdin -v trace -i "$1" -map 0:v:0 -c copy -bsf:v trace_headers -frames:v 1 -f null - 2>&1 |
        awk '/trace_headers/ && /Packet:/ { exit }
            /trace_headers/ {
                for (i = 1; i <= NF; i++) if ($i == "=") {
                    v[$(i - 2)] = $(i + 1)
                    if ($(i - 2) ~ /^sps_max_(dec_pic_buffering_minus1|num_reorder_pics|latency_increase_plus1)\[/)
                        dpb = dpb " " $(i - 2) "=" $(i + 1)
                }
            }
            END {
                if (v["pic_width_in_luma_samples"] == "" || v["pic_height_in_luma_samples"] == "") exit 1
                # 4:2:0 only (checked by the caller): offsets count chroma samples.
                print v["pic_width_in_luma_samples"] "," v["pic_height_in_luma_samples"] "," \
                    2 * v["conf_win_left_offset"] "," 2 * v["conf_win_right_offset"] "," \
                    2 * v["conf_win_top_offset"] "," 2 * v["conf_win_bottom_offset"] "," dpb
            }'
}

declare -A info=()
for name in "${sources[@]}"; do
    info[$name]=$(probe_file "$(source_of "$name")") || { echo "ffprobe failed on $name" >&2; exit 1; }
done

# Everything but size, time base, tag and decoder configuration must already
# agree.
not_normalizable() {
    echo "cannot normalize without re-encoding: $1" >&2
    exit 3
}
first=${sources[0]}
IFS='|' read -r codec0 profile0 pix0 tb0 _ _ _ _ layout0 <<<"${info[$first]}"
[ "$codec0" = hevc ] || not_normalizable "$first is $codec0, not HEVC"
[ "$pix0" = yuv420p ] || not_normalizable "$first is $pix0, not yuv420p"
min_w= min_h= max_w=0 max_h=0
declare -A time_bases=()
for name in "${sources[@]}"; do
    IFS='|' read -r codec profile pix tb w h _ _ layout <<<"${info[$name]}"
    if [ "$codec|$profile|$pix|$layout" != "$codec0|$profile0|$pix0|$layout0" ]; then
        not_normalizable "$name ($codec $profile $pix $layout) and $first ($codec0 $profile0 $pix0 $layout0) differ"
    fi
    time_bases[$tb]=1
    [ -z "$min_w" ] || [ "$w" -lt "$min_w" ] && min_w=$w
    [ -z "$min_h" ] || [ "$h" -lt "$min_h" ] && min_h=$h
    [ "$w" -gt "$max_w" ] && max_w=$w
    [ "$h" -gt "$max_h" ] && max_h=$h
done
if [ $((max_w - min_w)) -gt "$max_crop" ] || [ $((max_h - min_h)) -gt "$max_crop" ]; then
    not_normalizable "frame sizes range from ${min_w}x$min_h to ${max_w}x$max_h, more than MAX_CROP=$max_crop pixels apart"
fi
width=$min_w height=$min_h

# Different time bases become the least common multiple of their timescales,
# where every timestamp stays a whole number of ticks. The edit list counts in
# the movie timescale, by default milliseconds, which would round the
# durations, so that is set to the same. ffmpeg takes a 32-bit signed value.
time_base=$tb0 retime=()
if [ ${#time_bases[@]} -gt 1 ]; then
    mapfile -t mixed < <(printf '%s\n' "${!time_bases[@]}" | sort -V)
    timescale=1
    for tb in "${mixed[@]}"; do
        [[ $tb =~ ^1/([1-9][0-9]{0,8})$ ]] ||
            not_normalizable "the time bases (${mixed[*]}) differ and $tb cannot be converted exactly"
        n=${BASH_REMATCH[1]} a=$timescale b=${BASH_REMATCH[1]}
        while [ "$b" -ne 0 ]; do r=$((a % b)) a=$b b=$r; done
        timescale=$((timescale / a * n))
        [ "$timescale" -le 2147483647 ] ||
            not_normalizable "the time bases (${mixed[*]}) have no common multiple that MP4 can hold"
    done
    time_base=1/$timescale
    retime=(-video_track_timescale "$timescale" -movie_timescale "$timescale")
    echo "the episodes' time bases differ (${mixed[*]}); converting them exactly to $time_base" >&2
fi

# The new conformance window keeps each episode's left and top offsets and
# crops the rest from the right and bottom, so no picture moves. The SPS is
# shared by every episode that has the same extradata.
declare -A geometry=() crop=()
for name in "${sources[@]}"; do
    IFS='|' read -r _ _ _ _ _ _ _ hash _ <<<"${info[$name]}"
    if [ -z "${geometry[$hash]:-}" ]; then
        geometry[$hash]=$(sps_geometry "$(source_of "$name")") ||
            { echo "cannot read the SPS of $name" >&2; exit 1; }
    fi
    IFS=, read -r cw ch left _ top _ _ <<<"${geometry[$hash]}"
    right=$((cw - width - left)) bottom=$((ch - height - top))
    if [ $right -lt 0 ] || [ $bottom -lt 0 ] || [ $((right % 2)) -ne 0 ] || [ $((bottom % 2)) -ne 0 ]; then
        not_normalizable "$name (coded ${cw}x$ch) cannot be cropped to ${width}x$height in 4:2:0"
    fi
    crop[$name]="crop_left=$left:crop_right=$right:crop_top=$top:crop_bottom=$bottom"
done

# Extradata hashes whose picture buffering limits get raised to $raise_to.
declare -A raise_hash=()
raise_to=

# Writes $1 as $2 with its in-band VPS/SPS/PPS dropped and its VPS and SPS
# limits raised to $raise_to; with a third argument, only the first video
# frame. hevc-limits.py checks that no other parameter-set field changed.
raised_copy() {
    local strip=$2.strip.mp4 rc
    local -a pick=(-map 0)
    [ $# -lt 3 ] || pick=(-map 0:v:0 -frames:v 1)
    ffmpeg -v error -nostdin -y -i "$1" "${pick[@]}" -map_metadata 0 -c copy \
        -bsf:v "filter_units=remove_types=32|33|34" -tag:v hvc1 -f mp4 "$strip" &&
        python3 -I "$limits_tool" raise "$strip" "$2" "$raise_to"
    rc=$?
    rm -f "$strip"
    return $rc
}

# The extradata hash of each group of episodes (same extradata, same new
# window) after the bitstream filters in $1 and tag $2, from its first
# packet: episodes alike before end up alike after.
declare -A expected=()
sample_groups() {
    local name hash key sample src
    declare -gA group_result=()
    sample=$(mktemp "$dir/.normalize-sample-XXXXXX.mp4") || return 1
    for name in "${sources[@]}"; do
        IFS='|' read -r _ _ _ _ _ _ _ hash _ <<<"${info[$name]}"
        key="$hash|${crop[$name]}"
        if [ -z "${group_result[$key]:-}" ]; then
            src=$(source_of "$name")
            if [ -n "${raise_hash[$hash]:-}" ]; then
                if ! raised_copy "$src" "$sample.raised.mp4" first-frame; then
                    echo "raising the limits of $name failed" >&2
                    rm -f "$sample" "$sample.raised.mp4"
                    return 1
                fi
                src=$sample.raised.mp4
            fi
            if ! ffmpeg -v error -nostdin -y -i "$src" -map 0:v:0 -c copy -frames:v 1 \
                -bsf:v "$1hevc_metadata=${crop[$name]}" -tag:v "$2" -f mp4 "$sample" ||
                ! group_result[$key]=$(ffprobe -v error -show_data_hash sha256 -select_streams v:0 \
                    -show_entries stream=extradata_hash -of csv=p=0 "$sample"); then
                echo "hevc_metadata failed on $name" >&2
                rm -f "$sample" "$sample.raised.mp4"
                return 1
            fi
            rm -f "$sample.raised.mp4"
        fi
        expected[$name]=${group_result[$key]}
    done
    rm -f "$sample"
}

# Runs hevc-limits.py with its stdout in limits_out. Its exit 3 (the limits
# cannot be matched this way) declines the directory with its reason.
hevc_limits() {
    local err rc msg
    err=$(mktemp) || exit 1
    limits_out=$(python3 -I "$limits_tool" "$@" 2>"$err")
    rc=$?
    msg=$(cat "$err")
    rm -f "$err"
    case $rc in
    0) ;;
    3) not_normalizable "$msg" ;;
    *) echo "${msg:-hevc-limits.py $1 failed}" >&2; exit 1 ;;
    esac
}

# Chooses the limits every group can be raised to, and which groups need
# it, before any episode is touched: anything that rules raising out
# declines the directory here.
plan_raise() {
    local name hash why="the masters' SPS differ in picture buffering or reordering limits"
    local -a reps=()
    local -A limits_of=()
    command -v python3 >/dev/null || not_normalizable "$why, and raising them needs python3"
    ffmpeg -hide_banner -bsfs 2>/dev/null | grep -qx filter_units ||
        not_normalizable "$why, and raising them needs ffmpeg's filter_units bitstream filter"
    for name in "${sources[@]}"; do
        IFS='|' read -r _ _ _ _ _ _ _ hash _ <<<"${info[$name]}"
        [ -z "${limits_of[$hash]:-}" ] || continue
        hevc_limits limits "$(source_of "$name")"
        limits_of[$hash]=$limits_out
        reps+=("$(source_of "$name")")
    done
    hevc_limits target "${reps[@]}"
    raise_to=$limits_out
    for hash in "${!limits_of[@]}"; do
        [ "${limits_of[$hash]}" = "$raise_to" ] || raise_hash[$hash]=1
    done
    # Dropping in-band parameter sets is safe only when they repeat the
    # decoder configuration. Merged-only episodes are not rewritten.
    local raised=0
    for name in "${episodes[@]}"; do
        IFS='|' read -r _ _ _ _ _ _ _ hash _ <<<"${info[$name]}"
        [ -n "${raise_hash[$hash]:-}" ] || continue
        hevc_limits inband "$(source_of "$name")"
        raised=$((raised + 1))
    done
    local from
    from=$(for hash in "${!raise_hash[@]}"; do echo "${limits_of[$hash]}"; done | sort -u | paste -sd'/' -)
    echo "raising the picture buffering limits of $raised episode(s) from $from to $raise_to" >&2
}
# Cropping alone suffices when it leaves one decoder configuration.
sample_groups "" hvc1 || exit 1
configs=$(printf '%s\n' "${group_result[@]}" | sort -u | wc -l)
if [ "$configs" -eq 1 ]; then
    tag=hvc1 bsf_head=
else
    # A decoder that meets a deeper reorder or picture buffer mid-stream
    # (FFmpeg's, for one) mistimes the frames around the switch, so the
    # in-band form needs the same limits in every episode: lower ones are
    # raised (see the header).
    dpb_limits=$(for g in "${geometry[@]}"; do echo "${g#*,*,*,*,*,*,}"; done | sort -u | wc -l)
    if [ "$dpb_limits" -ne 1 ]; then
        plan_raise
    fi
    # hevc_mp4toannexb goes first: placed after hevc_metadata it inserts no
    # parameter sets. hevc_metadata then crops the in-band SPS too.
    tag=hev1 bsf_head=hevc_mp4toannexb,
    sample_groups "$bsf_head" hev1 || exit 1
fi
echo "target ${width}x$height, $tag; $configs decoder configuration(s) after cropping" >&2

# An episode is done when its file has the target size, time base, tag and
# decoder configuration: one rewritten earlier (its original kept), or, with
# hvc1, one that needed no change. A re-encode left by reencode-episodes.sh
# has another configuration, so it is rebuilt from its original.
matches_target() {
    local tb w h t hash
    IFS='|' read -r _ _ _ tb w h t hash _ <<<"$2"
    [ "$tb" = "$time_base" ] && [ "$w" = "$width" ] && [ "$h" = "$height" ] && [ "$t" = "$tag" ] && [ "$hash" = "${expected[$1]}" ]
}
pending=()
for name in "${episodes[@]}"; do
    if [ -f "$orig/$name" ]; then
        current=$(probe_file "$dir/$name") || current=
        matches_target "$name" "$current" && continue
    elif [ $tag = hvc1 ]; then
        matches_target "$name" "${info[$name]}" && continue
    fi
    pending+=("$name")
done
echo "${#pending[@]} of ${#episodes[@]} episodes to rewrite, $jobs_max at a time" >&2

stream_counts() {
    ffprobe -v error -show_entries stream=codec_type,nb_frames -of csv=p=0 "$1"
}
video_timing() {
    ffprobe -v error -select_streams v:0 -show_entries stream=start_time,duration -of csv=p=0 "$1"
}
# MD5 of every video packet's presentation and decode time in ticks of the
# target time base, given how many of those one of the file's own ticks is.
packet_times() {
    ffprobe -v error -select_streams v:0 -show_entries packet=pts,dts -of csv=p=0 "$1" |
        awk -F, -v k="$2" '{
            for (i = 1; i <= 2; i++) printf "%s ", ($i ~ /^-?[0-9]+$/ ? sprintf("%.0f", $i * k) : "?" $i)
            print ""
        }' | md5sum
}
# Whether two "start,duration" pairs agree. A changed time base allows the
# duration 1 ms: the source's edit list rounded it to milliseconds, and the
# new one is exact.
same_timing() {
    [ "$1" != "$2" ] || return 0
    [ ${#retime[@]} -gt 0 ] && [ "${1%%,*}" = "${2%%,*}" ] &&
        awk -v a="${1#*,}" -v b="${2#*,}" 'BEGIN {
            d = a - b
            exit !(a ~ /^[0-9.]+$/ && b ~ /^[0-9.]+$/ && d <= 0.001 && d >= -0.001)
        }'
}
# MD5 of every decoded frame, in output order, without timestamps.
frame_hashes() {
    ffmpeg -v error -nostdin -i "$1" -map 0:v:0 "${@:2}" -f framemd5 - | awk -F, '!/^#/ { print $NF }' | md5sum
}

# Runs as a background job; see reencode-episodes.sh for the signal handling.
normalize_one() {
    local name=$1 src tmp want got ff= tb hash input raised=
    src=$(source_of "$name")
    tmp=$dir/.$name.normalize.mp4
    IFS='|' read -r _ _ _ tb _ _ _ hash _ <<<"${info[$name]}"
    [ -z "${raise_hash[$hash]:-}" ] || raised=$dir/.$name.raise.mp4
    trap 'kill -TERM "$ff" 2>/dev/null; wait "$ff" 2>/dev/null; rm -f "$tmp" ${raised:+"$raised" "$raised.strip.mp4"}; exit 130' INT TERM
    # The rewrite starts from the raised copy; every check below still
    # compares with the original.
    input=$src
    if [ -n "$raised" ]; then
        if ! raised_copy "$src" "$raised"; then
            rm -f "$raised"
            echo "$name: raising its picture buffering limits failed" >&2
            return 1
        fi
        input=$raised
    fi
    ffmpeg -v error -nostdin -y -i "$input" -map 0 -map_metadata 0 -c copy \
        -bsf:v "${bsf_head}hevc_metadata=${crop[$name]}" -tag:v "$tag" "${retime[@]}" -f mp4 "$tmp" &
    ff=$!
    wait "$ff"
    local rc=$?
    [ -z "$raised" ] || rm -f "$raised"
    if [ $rc -ne 0 ]; then
        rm -f "$tmp"
        echo "$name: ffmpeg failed" >&2
        return 1
    fi
    want=$(stream_counts "$src") got=$(stream_counts "$tmp")
    if [ "$want" != "$got" ]; then
        rm -f "$tmp"
        echo "$name: packet counts changed (source: ${want//$'\n'/ }; new: ${got//$'\n'/ })" >&2
        return 1
    fi
    want=$(video_timing "$src") got=$(video_timing "$tmp")
    if ! same_timing "$want" "$got"; then
        rm -f "$tmp"
        echo "$name: video start/duration changed from $want to $got" >&2
        return 1
    fi
    if [ ${#retime[@]} -gt 0 ]; then
        want=$(packet_times "$src" $((${time_base#1/} / ${tb#1/}))) got=$(packet_times "$tmp" 1)
        if [ "$want" != "$got" ]; then
            rm -f "$tmp"
            echo "$name: video timestamps changed in the conversion from $tb to $time_base" >&2
            return 1
        fi
    fi
    # The decoder can only switch to this episode's parameter sets if its
    # first picture carries them.
    if [ $tag = hev1 ] && ! ffmpeg -nostdin -v trace -i "$tmp" -map 0:v:0 -c copy -bsf:v trace_headers \
        -frames:v 1 -f null - 2>&1 | awk '/trace_headers/ && /Packet:/ { p = 1 } p && /33\(SPS\)/ { f = 1 } END { exit !f }'; then
        rm -f "$tmp"
        echo "$name: no in-band SPS before the first picture" >&2
        return 1
    fi
    # The decoder applies the original window first; the remaining crop
    # comes off the right and bottom, as in the new window.
    want=$(frame_hashes "$src" -vf "crop=$width:$height:0:0") got=$(frame_hashes "$tmp")
    if [ "$want" != "$got" ] || [ "$got" = "$(printf '' | md5sum)" ]; then
        rm -f "$tmp"
        echo "$name: decoded frames differ from the original's" >&2
        return 1
    fi
    trap '' INT TERM
    if [ ! -f "$orig/$name" ]; then
        mkdir -p "$orig" && mv "$dir/$name" "$orig/$name" || { rm -f "$tmp"; return 1; }
    fi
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
    rm -f "$dir"/.第*集.mp4.normalize.mp4 "$dir"/.第*集.mp4.raise.mp4 "$dir"/.第*集.mp4.raise.mp4.strip.mp4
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
    normalize_one "$name" &
    running[$!]=$name
done
while [ ${#running[@]} -gt 0 ]; do
    reap
done
echo "rewrote $((${#pending[@]} - ${#failed[@]})) episode(s) in $((SECONDS - start))s" >&2
if [ ${#failed[@]} -gt 0 ]; then
    echo "failed: ${failed[*]}; re-run to retry them" >&2
    exit 1
fi

# The merge compares these fields; with hev1 the decoder configuration may
# differ, since each episode carries its own in-band.
declare -A formats=()
for name in "${episodes[@]}"; do
    IFS='|' read -r codec profile pix tb w h t hash layout <<<"$(probe_file "$dir/$name")"
    [ $tag = hev1 ] && hash=in-band
    formats["$codec|$profile|$pix|$tb|$w|$h|$t|$hash|$layout"]+=" ${name%.mp4}"
done
if [ ${#formats[@]} -ne 1 ]; then
    echo "the episodes still have ${#formats[@]} video formats; the merge will refuse them:" >&2
    for format in "${!formats[@]}"; do
        read -ra names <<<"${formats[$format]}"
        echo "  ${#names[@]}: ${names[*]:0:8}$([ ${#names[@]} -le 8 ] || echo ' ...')" >&2
    done
    exit 1
fi
echo "all ${#episodes[@]} episodes now share one video format ($tag); re-run the download to merge them." >&2
[ ! -d "$orig" ] || echo "originals are in $orig; delete them once the merged file looks right." >&2
