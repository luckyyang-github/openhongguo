#!/usr/bin/env bash
# Lower the background music of a merged file so that speech stands out.
#
# Usage: lower-music.sh [--music-db DB] <merged.mp4> [output.mp4]
#        lower-music.sh --setup
#   e.g. lower-music.sh --music-db 20 /mnt/d/Videos/某剧/第7季.mp4
#
# Writes <merged>_音乐减弱.mp4 beside the input unless an output is given.
# The input is never changed, and an existing output is never overwritten.
# The video is copied packet for packet; only the audio is re-encoded.
# scripts/lower-music.py has the method.
#
# It needs an NVIDIA GPU with about 6 GB of free memory. The first run (or
# --setup, which does nothing else) installs a Python environment, the model
# code at a pinned commit and two checksummed models, about 7 GB together,
# into .tools/lower-music in this repo, which git ignores.
#
# Environment:
#   OHG_MUSIC_HOME  where the environment and models live (default: .tools/lower-music)
#   PIP_INDEX_URL   package index for the setup, such as a nearby mirror
#   HF_ENDPOINT     Hugging Face mirror tried first for the speech model
set -euo pipefail

repo_root=$(cd "$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")/.." && pwd)
home=${OHG_MUSIC_HOME:-$repo_root/.tools/lower-music}
code_url=https://github.com/ZFTurbo/Music-Source-Separation-Training
code_commit=ab36bf44349ef66937cab824ee4007cef8ffa782
packages=(torch==2.11.0 torchaudio==2.11.0 numpy==2.4.4 scipy==1.17.1 librosa==1.0.1 einops==0.8.2
    rotary-embedding-torch==0.9.2 beartype==0.23.1 pytorch-lightning==2.6.6 spafe==0.3.2 pyyaml==6.0.3)

# fetch <file> <sha256> <url>...: tries each URL until the checksum matches.
fetch() {
    local file=$1 sum=$2 url
    shift 2
    if [ -f "$file" ] && echo "$sum  $file" | sha256sum -c --status; then return 0; fi
    for url in "$@"; do
        echo "downloading $url" >&2
        if command -v aria2c >/dev/null; then
            aria2c -q -x16 -s16 -k1M -c --allow-overwrite=true --max-tries=20 --retry-wait=2 \
                -d "$(dirname "$file")" -o "$(basename "$file").part" "$url" || continue
        else
            curl -fL --retry 10 --retry-delay 2 -C - -o "$file.part" "$url" || continue
        fi
        if echo "$sum  $file.part" | sha256sum -c --status; then
            mv -- "$file.part" "$file"
            return 0
        fi
        echo "checksum mismatch: $url" >&2
        rm -f -- "$file.part"
    done
    echo "could not download $(basename "$file")" >&2
    return 1
}

setup() {
    local stamp="$code_commit ${packages[*]}"
    if [ -f "$home/ready" ] && [ "$(cat "$home/ready")" = "$stamp" ]; then return 0; fi
    echo "=== setting up music separation in $home (first use only) ===" >&2
    mkdir -p "$home/models"
    if [ ! -x "$home/venv/bin/python" ]; then
        if command -v uv >/dev/null; then uv venv -q "$home/venv"; else python3 -m venv "$home/venv"; fi
    fi
    if command -v uv >/dev/null; then
        uv pip install -q --python "$home/venv/bin/python" ${PIP_INDEX_URL:+--index-url "$PIP_INDEX_URL"} "${packages[@]}"
    else
        "$home/venv/bin/python" -m pip install -q "${packages[@]}"
    fi
    if [ "$(git -C "$home/code" rev-parse HEAD 2>/dev/null)" != "$code_commit" ]; then
        git init -q "$home/code"
        git -C "$home/code" fetch -q --depth 1 "$code_url" "$code_commit"
        git -C "$home/code" checkout -q --detach FETCH_HEAD
    fi
    fetch "$home/models/bandit_plus.ckpt" c48284779f7d1258a6527d3aaa18a532d45c1f506e2dcc25d5ab179a8c5e2573 \
        "$code_url/releases/download/v.1.0.3/model_bandit_plus_dnr_sdr_11.47.chpt"
    local path=KimberleyJSN/melbandroformer/resolve/main/MelBandRoformer.ckpt
    fetch "$home/models/mel_band_roformer.ckpt" 87201f4d31afb5bc79993230fc49446918425574db48c01c405e44f365c7559e \
        ${HF_ENDPOINT:+"$HF_ENDPOINT/$path"} "https://huggingface.co/$path" "https://hf-mirror.com/$path"
    echo "$stamp" >"$home/ready"
}

case ${1:-} in
'' | -h | --help)
    awk 'NR == 1 { next } /^#/ { sub(/^# ?/, ""); print; next } { exit }' "$0"
    exit 2 ;;
--setup)
    setup
    exit 0 ;;
esac
for tool in ffmpeg ffprobe; do
    command -v "$tool" >/dev/null || { echo "$tool not found on PATH" >&2; exit 1; }
done
setup
# -I keeps the current directory and PYTHON* variables out of the imports.
exec "$home/venv/bin/python" -I "$repo_root/scripts/lower-music.py" --home "$home" "$@"
