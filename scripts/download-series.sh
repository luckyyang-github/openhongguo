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
# so a round only fetches what earlier rounds missed. The loop stops when ohg
# exits 0 (all episodes saved and merged), on exit 2 (bad arguments), when
# every merged file already exists, or on a merge error such as an episode
# shorter than the catalog says, mismatched video formats or a failed
# verification: those come from files already on disk, so retrying cannot
# fix them (for mismatched video formats it names
# scripts/reencode-episodes.sh). With --pick the series is chosen once up
# front; every round then uses its ID.
#
# Each merged file is checked against its episodes, which are then deleted
# (ohg --delete-episodes); a merge over 150 episodes becomes several files,
# such as <merged-name>_第001-150集.mp4.
#
# Environment:
#   OHG             ohg binary (default: bin/ohg in this repo, else ohg on PATH)
#   MAX_ATTEMPTS    rounds before giving up; 0 = no limit (default 0)
#   RETRY_DELAY     seconds between rounds, doubled each failure (default 60)
#   MAX_DELAY       cap for RETRY_DELAY growth (default 900)
#   RETRY_FOR       ohg --retry-for within a round, unless given in the flags (default 10m)
#   KEEP_PROXY=1    keep the proxy variables instead of going direct
#   KEEP_EPISODES=1 keep the episode files after merging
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

repo_root=$(cd "$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")/.." && pwd)
ohg=${OHG:-$repo_root/bin/ohg}
[ -x "$ohg" ] || ohg=$(command -v ohg) || { echo "ohg not found; run: go build -o bin/ohg ./cmd/ohg" >&2; exit 1; }
for tool in ffmpeg ffprobe; do
    command -v "$tool" >/dev/null || { echo "$tool not found on PATH" >&2; exit 1; }
done

# Go and ffmpeg both read these variables; clearing them sends every request
# (catalog API, playback API, CDN media) straight out instead of via the proxy.
if [ "${KEEP_PROXY:-0}" != 1 ]; then
    unset http_proxy https_proxy HTTP_PROXY HTTPS_PROXY all_proxy ALL_PROXY ftp_proxy FTP_PROXY
    export no_proxy='*' NO_PROXY='*'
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
            --episodes|--dir|--jobs|--quality|--merge|--merge-name|--retry-for) args+=("$arg"); skip=1; continue ;;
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

# Errors from the merge step (internal/media/concat.go) or a bad cached
# episode: they depend on local files, not on the service, so stop on them.
merge_error='cannot stream-copy|ffmpeg concat:|ffprobe |video duration|video start time|unsupported audio format|verify merge|delete episode|invalid existing episode file|no episodes to merge'

errlog=$(mktemp)
child=
# ohg and sleep run in the background and are waited on, so a signal reaches
# this trap at once. Non-interactive bash starts background jobs with SIGINT
# ignored, hence forwarding TERM, which ohg handles like Ctrl-C.
on_signal() {
    [ -n "$child" ] && kill -TERM "$child" 2>/dev/null && wait "$child" 2>/dev/null
    echo >&2
    echo "interrupted after $attempt round(s); re-run to resume" >&2
    exit 130
}
trap 'rm -f "$errlog"' EXIT
trap on_signal INT TERM

while :; do
    attempt=$((attempt + 1))
    echo "=== round $attempt  $(date '+%F %T') ===" >&2
    "$ohg" download "$@" 2> >(tee "$errlog" >&2) &
    child=$!
    wait "$child"
    rc=$?
    child=
    wait  # let tee flush before errlog is read
    if [ $rc -eq 0 ]; then
        echo "=== done in $attempt round(s) ===" >&2
        exit 0
    fi
    if [ $rc -eq 2 ]; then
        echo "ohg rejected the arguments (exit 2); not retrying" >&2
        exit 2
    fi
    if grep -q 'file already exists' "$errlog"; then
        echo "already merged (see above); delete the merged file to merge again" >&2
        exit "$rc"
    fi
    if grep -q 'cannot stream-copy' "$errlog"; then
        # The episodes came from different masters; only a re-encode to one
        # format lets the merge copy their video. They are in the merged
        # name's directory (see ohg --merge-name).
        dir= prev=
        for arg in "$@"; do
            case $arg in --dir=*) dir=${arg#--dir=} ;; esac
            [ "$prev" = --dir ] && dir=$arg
            prev=$arg
        done
        episode_dir=$(printf '%q' "${dir:+$dir/}${merge_name%.[mM][pP]4}")
        [ -n "$dir" ] || episode_dir="<download-dir>/$episode_dir"
        echo "the episodes' video formats differ; re-encode them on the GPU with" >&2
        echo "  $repo_root/scripts/reencode-episodes.sh $episode_dir" >&2
        echo "then re-run this command" >&2
        exit "$rc"
    fi
    if grep -Eq "$merge_error" "$errlog"; then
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
