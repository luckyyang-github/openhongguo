#!/usr/bin/env bash
# Download a series with ohg, re-running until every episode is saved, and
# merge it into a file whose name is required.
#
# Usage: download-series.sh <detail-url|series-id|title> <merged-name> [ohg download flags...]
#   e.g. download-series.sh "https://hongguoduanju.com/detail?series_id=7684198070774402110" 第7季
#
# The series and the merged name come first, before any flag. The merged
# file is <dir>/<merged-name>.mp4 (ohg --merge-name; a trailing .mp4 on the
# name is optional), where <dir> is --dir or else the series title. The
# episodes are kept apart in <dir>/<merged-name>/, removed once merged and
# empty, so several seasons can share one --dir. With --episodes only the
# selected episodes are merged.
#
# Each round is a plain `ohg download`, which skips episodes already on disk,
# so a round only fetches what earlier rounds missed. It checks each of those
# files first and downloads again one that is empty, truncated or shorter
# than the catalog says. When a merge stops on
# mismatched video formats ("cannot stream-copy ..."), the script first runs
# scripts/normalize-episodes.sh on <dir>/<merged-name>, which makes HEVC
# episodes that differ by a few pixels, in frame rate or in their parameter
# sets mergeable without re-encoding (no quality loss; original files kept in
# <dir>/<merged-name>/originals/ until the merge). Only when that reports the
# episodes need re-encoding does it run scripts/reencode-episodes.sh (keeping
# original files there too). Either way it immediately runs another
# `ohg download` round to merge. The loop stops when ohg exits 0 (all episodes
# saved and merged), on exit 2 (bad arguments), when every merged file already
# exists, or on other merge errors (such as an episode shorter than the catalog says,
# a failed verification, a failed normalize or re-encode, or formats that
# still cannot stream-copy after either): those come from files already on
# disk, so retrying cannot fix them. With --pick the series is chosen once up
# front; every round then uses its ID.
#
# Each merged file is checked against its episodes, which are then deleted
# (ohg --delete-episodes); a merge over 150 episodes becomes several files,
# such as <merged-name>_第001-150集.mp4. Once all of them are done, the merged
# episodes' files in originals/ are deleted too. After a re-encode, which is
# lossy, those are the better copy: KEEP_ORIGINALS=1 keeps them.
#
# When playback stops answering the anonymous device ("anonymous response
# was empty", after about 150 episodes), ohg download registers a new one and
# carries on, up to --device-resets N times per round (default 20). It stops
# replacing devices once a new one answers empty before resolving anything:
# playback itself is then down, and the rounds wait it out.
# --new-device discards the anonymous device once, before the first round
# (ohg device reset), so the run registers a new one; it is rarely needed.
#
# --lower-music[=DB] lowers the background music of every merged file by DB
# (default 20) so that speech stands out, with scripts/lower-music.sh: each
# <name>.mp4 gets a <name>_音乐减弱.mp4 beside it and stays as it is. With
# the merged files already on disk only this step runs, so the same command
# also works after a finished download. It needs an NVIDIA GPU; its first use
# installs about 7 GB into .tools/ before the download starts.
#
# Environment:
#   OHG             ohg binary (default: bin/ohg in this repo, else ohg on PATH)
#   REENCODE        re-encode script (default: scripts/reencode-episodes.sh); CQ, JOBS and SIZE pass through
#   NORMALIZE       lossless normalize script (default: scripts/normalize-episodes.sh); JOBS and
#                   MAX_CROP pass through; "none" goes straight to re-encoding
#   LOWER_MUSIC     music-lowering script (default: scripts/lower-music.sh)
#   MAX_ATTEMPTS    rounds before giving up; 0 = no limit (default 0)
#   RETRY_DELAY     seconds between rounds, doubled each failure (default 60)
#   MAX_DELAY       cap for RETRY_DELAY growth (default 900)
#   RETRY_FOR       ohg --retry-for within a round, unless given in the flags (default 10m)
#   KEEP_PROXY=1    keep the proxy variables instead of going direct
#   KEEP_EPISODES=1 keep the episode files, and any originals/, after merging
#   KEEP_ORIGINALS=1 keep only originals/ after merging
set -uo pipefail

if [ $# -lt 2 ]; then
    # The header comment, up to the first line of code.
    sed -n '2,/^[^#]/s/^# \{0,1\}//p' "$0"
    exit 2
fi
for arg in "$1" "$2"; do
    case $arg in -*)
        echo "the series and the merged file name come first, before any flag; run without arguments for usage" >&2
        exit 2 ;;
    esac
done
# ohg checks the name (a plain file name) and places it in the download dir.
merge_name=$2
set -- "$1" "${@:3}"
# --new-device acts once, below; handed to every round it would register a
# new device on each retry. After a "--" it is an operand and stays.
# --lower-music is this script's own flag; ohg does not know it.
new_device=0 music_db=
kept=() after_dashdash=0
for arg in "$@"; do
    if [ $after_dashdash -eq 0 ]; then
        case $arg in
        --) after_dashdash=1 ;;
        --new-device) new_device=1; continue ;;
        --lower-music) music_db=20; continue ;;
        --lower-music=*)
            music_db=${arg#*=}
            if ! [[ $music_db =~ ^[1-9][0-9]?$ ]] || [ "$music_db" -gt 60 ]; then
                echo "--lower-music takes a whole number of dB from 1 to 60" >&2
                exit 2
            fi
            continue ;;
        esac
    fi
    kept+=("$arg")
done
set -- "${kept[@]}"

repo_root=$(cd "$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")/.." && pwd)
ohg=${OHG:-$repo_root/bin/ohg}
[ -x "$ohg" ] || ohg=$(command -v ohg) || { echo "ohg not found; run: go build -o bin/ohg ./cmd/ohg" >&2; exit 1; }
reencode=${REENCODE:-$repo_root/scripts/reencode-episodes.sh}
normalize=${NORMALIZE:-$repo_root/scripts/normalize-episodes.sh}
lower_music=${LOWER_MUSIC:-$repo_root/scripts/lower-music.sh}
for tool in ffmpeg ffprobe; do
    command -v "$tool" >/dev/null || { echo "$tool not found on PATH" >&2; exit 1; }
done

# Go and ffmpeg both read these variables; clearing them sends every request
# (catalog API, playback API, CDN media) straight out instead of via the proxy.
if [ "${KEEP_PROXY:-0}" != 1 ]; then
    unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY all_proxy ALL_PROXY ftp_proxy FTP_PROXY
    export no_proxy='*' NO_PROXY='*'
fi

# Set up before the download, which can take hours, so a failed setup shows now.
if [ -n "$music_db" ]; then
    "$lower_music" --setup || { echo "cannot set up --lower-music (see above)" >&2; exit 1; }
fi

if [ $new_device -eq 1 ]; then
    echo "=== discarding the anonymous device; the next request registers a new one ===" >&2
    "$ohg" device reset || exit $?
fi

max_attempts=${MAX_ATTEMPTS:-0}
delay=${RETRY_DELAY:-60}
max_delay=${MAX_DELAY:-900}
attempt=0

# --pick: ask once here, then hand every round the chosen ID, so a retry
# never prompts again. Mirrors ohg's own pick: the first 10 search results.
pick=0
for arg in "$@"; do
    case $arg in --pick|--pick=true) pick=1 ;; esac
done
if [ $pick -eq 1 ]; then
    args=() title= title_at=-1 after_dashdash=0 skip=0
    for arg in "$@"; do
        if [ $skip -eq 1 ]; then args+=("$arg"); skip=0; continue; fi
        if [ $after_dashdash -eq 0 ]; then
            case $arg in
            --pick|--pick=*) continue ;;
            --) after_dashdash=1; args+=("$arg"); continue ;;
            --episodes|--dir|--jobs|--quality|--merge|--merge-name|--retry-for|--device-resets) args+=("$arg"); skip=1; continue ;;
            --*) args+=("$arg"); continue ;;
            esac
        fi
        if [ $title_at -lt 0 ]; then title=$arg; title_at=${#args[@]}; fi
        args+=("$arg")
    done
    if [ $title_at -lt 0 ]; then
        echo "--pick needs a title" >&2
        exit 2
    fi
    results=$("$ohg" search "$title" --page-size 10) || exit $?
    ids=() n=0
    while IFS=$'\t' read -r id name count; do
        [ -z "$id" ] || [ "$id" = cursor ] && continue
        n=$((n + 1))
        ids+=("$id")
        printf '%2d) %s (%s episodes)\n' "$n" "$name" "$count" >&2
    done <<<"$results"
    if [ $n -eq 0 ]; then
        echo "no series matches \"$title\"" >&2
        exit 1
    fi
    printf 'choose 1-%d: ' "$n" >&2
    read -r choice || choice=
    case $choice in
    '' | *[!0-9]*) echo "choose a number from 1 to $n" >&2; exit 2 ;;
    esac
    if [ "$choice" -lt 1 ] || [ "$choice" -gt $n ]; then
        echo "choose a number from 1 to $n" >&2
        exit 2
    fi
    args[title_at]=${ids[choice - 1]}
    echo "series ID ${args[title_at]}; later rounds reuse it" >&2
    set -- "${args[@]}"
fi

# Defaults go before the caller's arguments so a trailing `--` keeps its
# meaning; ohg accepts flags before the positional argument.
has_retry_for=0
for arg in "$@"; do
    case $arg in --retry-for|--retry-for=*) has_retry_for=1 ;; esac
done
if [ $has_retry_for -eq 0 ]; then
    set -- --retry-for "${RETRY_FOR:-10m}" "$@"
fi
# ohg deletes a merge's episodes only after checking the merged file against
# them, and does nothing extra when a round merges nothing.
if [ "${KEEP_EPISODES:-0}" != 1 ]; then
    set -- --delete-episodes "$@"
fi
set -- --merge-name "$merge_name" "$@"

# Download errors from a broken existing file on disk, an unplayable catalog
# entry, or a missing local ffmpeg codec/encoder: retrying cannot fix them.
fatal_download_error='invalid existing episode file|requires ffmpeg built with bvc2 decoder|no usable HEVC or H\.264 encoder|Could not find tag for codec none|is missing from the catalog|is unavailable for playback'
# Errors from the merge step (internal/media/concat.go), which runs only once
# every episode is on disk: retrying cannot fix them either.
merge_error='cannot stream-copy|ffmpeg concat:|ffprobe |video duration|video start time|unsupported audio format|verify merge|delete episode|no episodes to merge'

tmpdir=$(mktemp -d)
outlog=$tmpdir/out.log
errlog=$tmpdir/err.log
mkfifo "$tmpdir/out.fifo" "$tmpdir/err.fifo"
child=
tee_out=
tee_err=
reencoded=0
normalized=0
# Runs a step on the episode directory ($1) as a waited-on background job, so
# a signal reaches on_signal at once, holding a lock on the directory so two
# runs never rewrite the same episodes.
run_locked() {
    local lock=$1 rc
    shift
    (
        if command -v flock >/dev/null 2>&1; then
            exec 9<"$lock" || exit 1
            flock 9 || exit 1
        fi
        exec "$@"
    ) &
    child=$!
    wait "$child"
    rc=$?
    child=
    return $rc
}
# Deletes the originals of the episodes this selection merged, after a round
# that finished every merge: those ohg reports deleted, which follows only a
# verified merge, and those in the parts it found on disk, merged by an
# interrupted earlier run. An original whose episode, or the temp file of an
# unfinished swap, is still beside it stays, as does anything else in
# originals/, such as those kept from another selection, and the directory
# then.
delete_merged_originals() {
    local key path state name n last dir= orig
    local -a covered=() merged=()
    while IFS=$'\t' read -r key path state; do
        name=${path##*/}
        if [ "$state" = deleted ] && [[ $name =~ ^第([0-9]+)集\.mp4$ ]]; then
            covered[10#${BASH_REMATCH[1]}]=1
            dir=${path%/*}
        elif [ "$key $state" = "merged exists" ] && [[ $name =~ _第([0-9]+)(-([0-9]+))?集\.mp4$ ]]; then
            n=$((10#${BASH_REMATCH[1]})) last=$((10#${BASH_REMATCH[3]:-${BASH_REMATCH[1]}}))
            for (( ; n <= last; n++)); do covered[n]=1; done
        fi
    done <"$outlog"
    [ -n "$dir" ] || return 0
    case $dir in -*) dir=./$dir ;; esac
    orig=$dir/originals
    [ -d "$orig" ] || return 0
    for path in "$orig"/第*集.mp4; do
        name=${path##*/}
        [[ -f $path && $name =~ ^第([0-9]+)集\.mp4$ && -n ${covered[10#${BASH_REMATCH[1]}]:-} ]] || continue
        [ ! -e "$dir/$name" ] && [ ! -e "$dir/.$name.normalize.mp4" ] &&
            [ ! -e "$dir/.$name.reencode.mp4" ] || continue
        merged+=("$path")
    done
    if [ ${#merged[@]} -gt 0 ]; then
        if ! rm -f -- "${merged[@]}"; then
            echo "warning: could not delete every original in $orig; the merge itself is complete" >&2
            return 0
        fi
        echo "deleted ${#merged[@]} merged original(s) from $orig" >&2
    fi
    rmdir -- "$orig" 2>/dev/null && rmdir -- "$dir" 2>/dev/null
    return 0
}
# Lowers the music of every merged file the last round reported, new or
# already there, that has no lowered copy yet.
lower_merged_music() {
    local key path state out rc
    local -a files=()
    [ -n "$music_db" ] || return 0
    while IFS=$'\t' read -r key path state; do
        [ "$key" = merged ] && files+=("$path")
    done <"$outlog"
    for path in ${files[@]+"${files[@]}"}; do
        case $path in -*) path=./$path ;; esac
        out=${path%.*}_音乐减弱.mp4
        if [ -e "$out" ]; then
            echo "music already lowered: $out" >&2
            continue
        fi
        echo "=== lowering the music of $path by $music_db dB ===" >&2
        "$lower_music" --music-db "$music_db" "$path" "$out" &
        child=$!
        wait "$child"
        rc=$?
        child=
        if [ $rc -ne 0 ]; then
            echo "lowering the music failed (exit $rc); $path is complete, re-run the same command to retry only this step" >&2
            return $rc
        fi
    done
}
# ohg, the normalize, re-encode and music scripts and sleep run in the
# background and are waited on, so a signal reaches this trap at once.
# Non-interactive bash starts background jobs with SIGINT ignored, hence
# forwarding TERM, which ohg and the scripts handle like Ctrl-C.
on_signal() {
    [ -n "$child" ] && kill -TERM "$child" 2>/dev/null && wait "$child" 2>/dev/null
    [ -n "$tee_out" ] && kill -TERM "$tee_out" 2>/dev/null
    [ -n "$tee_err" ] && kill -TERM "$tee_err" 2>/dev/null
    wait 2>/dev/null
    echo >&2
    echo "interrupted after $attempt round(s); re-run to resume" >&2
    exit 130
}
trap 'rm -rf "$tmpdir"' EXIT
trap on_signal INT TERM

while :; do
    attempt=$((attempt + 1))
    echo "=== round $attempt  $(date '+%F %T') ===" >&2
    : >"$outlog"
    : >"$errlog"
    tee "$outlog" <"$tmpdir/out.fifo" &
    tee_out=$!
    tee "$errlog" <"$tmpdir/err.fifo" >&2 &
    tee_err=$!
    "$ohg" download "$@" >"$tmpdir/out.fifo" 2>"$tmpdir/err.fifo" &
    child=$!
    wait "$child"
    rc=$?
    child=
    wait "$tee_out" "$tee_err"
    tee_out= tee_err=
    if [ $rc -eq 0 ]; then
        [ "${KEEP_ORIGINALS:-0}" = 1 ] || delete_merged_originals
        lower_merged_music || exit $?
        echo "=== done in $attempt round(s) ===" >&2
        exit 0
    fi
    if [ $rc -eq 2 ]; then
        echo "ohg rejected the arguments (exit 2); not retrying" >&2
        exit 2
    fi
    if grep -q 'file already exists' "$errlog"; then
        if [ -n "$music_db" ] && grep -q '^merged' "$outlog"; then
            lower_merged_music
            exit $?
        fi
        echo "already merged (see above); delete the merged file to merge again" >&2
        exit "$rc"
    fi
    if grep -q 'cannot stream-copy' "$errlog"; then
        if [ $reencoded -eq 1 ]; then
            echo "merge still cannot stream-copy after re-encoding (see above); fix the episodes, then re-run" >&2
            exit "$rc"
        fi
        if [ $normalized -eq 1 ]; then
            echo "merge still cannot stream-copy after normalizing (see above); fix the episodes, then re-run" >&2
            exit "$rc"
        fi
        if [ "$max_attempts" -gt 0 ] && [ "$attempt" -ge "$max_attempts" ]; then
            echo "giving up after $attempt round(s) (last exit $rc)" >&2
            exit "$rc"
        fi
        # The episodes came from different masters. First try to make them
        # mergeable without re-encoding; when that cannot work, re-encode
        # them to one format on the GPU. Either way the next round can
        # stream-copy and merge them.
        # Read the episode directory from ohg's per-episode progress lines,
        # which carry the resolved series title when --dir is unset.
        episode_path=$(awk -F'\t' '$1 ~ /^[0-9]+$/ && NF >= 3 && ($NF == "exists" || $NF ~ /^[0-9]+$/) {
            sub(/^[0-9]+\t/, "")
            sub(/\t(exists|[0-9]+)$/, "")
            print
            exit
        }' "$outlog")
        episode_dir=
        if [ -n "$episode_path" ]; then
            episode_dir=$(dirname -- "$episode_path")
        else
            dir= want_dir=0
            for arg in "$@"; do
                if [ $want_dir -eq 1 ]; then dir=$arg; want_dir=0; continue; fi
                case $arg in
                --) break ;;
                --dir) want_dir=1 ;;
                --dir=*) dir=${arg#--dir=} ;;
                esac
            done
            [ -n "$dir" ] && episode_dir="$dir/${merge_name%.[mM][pP]4}"
        fi
        case $episode_dir in -*) episode_dir=./$episode_dir ;; esac
        if [ -z "$episode_dir" ] || [ ! -d "$episode_dir" ]; then
            echo "cannot locate the episode directory to normalize or re-encode${episode_dir:+ ($episode_dir)}" >&2
            exit "$rc"
        fi
        if [ "$normalize" != none ]; then
            if [ ! -x "$normalize" ]; then
                echo "normalize script not found: $normalize" >&2
                exit 1
            fi
            echo "=== episodes' video formats differ; normalizing $episode_dir without re-encoding ===" >&2
            run_locked "$episode_dir" "$normalize" "$episode_dir"
            normalize_rc=$?
            if [ $normalize_rc -eq 0 ]; then
                normalized=1
                echo "=== normalize complete; resuming merge ===" >&2
                continue
            fi
            # Exit 3: the episodes need re-encoding and were left untouched.
            if [ $normalize_rc -ne 3 ]; then
                echo "normalize failed (exit $normalize_rc); fix the issue above, then re-run" >&2
                exit "$normalize_rc"
            fi
        fi
        if [ ! -x "$reencode" ]; then
            echo "re-encode script not found: $reencode" >&2
            exit 1
        fi
        echo "=== episodes' video formats differ; re-encoding $episode_dir ===" >&2
        run_locked "$episode_dir" "$reencode" "$episode_dir"
        reencode_rc=$?
        if [ $reencode_rc -ne 0 ]; then
            echo "re-encode failed (exit $reencode_rc); fix the issue above, then re-run" >&2
            exit "$reencode_rc"
        fi
        reencoded=1
        echo "=== re-encode complete; resuming merge ===" >&2
        continue
    fi
    if grep -Eq "$fatal_download_error" "$errlog"; then
        echo "download failed on a local file, codec, or catalog entry that retrying cannot fix (see the error above); fix it, then re-run" >&2
        exit "$rc"
    fi
    # Per-episode lines ("ohg: episode N: ...") are download notes, such as a
    # re-downloaded file's failed check, never the merge step's error. The
    # last grep reads to the end without -q: under pipefail, a first grep
    # cut off by SIGPIPE would fail the test.
    if ! grep -q 'episodes failed; missing episodes:' "$errlog" &&
        grep -v '^ohg: episode [0-9]*: ' "$errlog" | grep -E "$merge_error" >/dev/null; then
        echo "merge step failed on files already on disk (see the error above); fix them, then re-run" >&2
        exit "$rc"
    fi
    if [ "$max_attempts" -gt 0 ] && [ "$attempt" -ge "$max_attempts" ]; then
        echo "giving up after $attempt round(s) (last exit $rc)" >&2
        exit "$rc"
    fi
    echo "round $attempt exited $rc; retrying in ${delay}s" >&2
    sleep "$delay" &
    child=$!
    wait "$child"
    child=
    delay=$((delay * 2))
    [ "$delay" -gt "$max_delay" ] && delay=$max_delay
done
