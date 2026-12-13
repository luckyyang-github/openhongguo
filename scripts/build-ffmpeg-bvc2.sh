#!/usr/bin/env bash
# Build jellyfin-ffmpeg with the bytevc2 (bvc2) decoder patch and full
# filters/BSFs required by ohg and scripts/reencode-episodes.sh.
#
# Usage: build-ffmpeg-bvc2.sh [options]
#
# Options:
#   --prefix DIR          Install prefix (default: $HOME/.local/opt/ffmpeg-bvc2)
#   --deps-dir DIR        User-space dependency prefix (default: $HOME/.local/opt/ffmpeg-bvc2-deps)
#   --bootstrap-deps      Install build dependencies into --deps-dir via micromamba (no root needed)
#   --src-dir DIR         Source checkout directory (default: temporary directory)
#   --keep-src            Keep the temporary source directory after building
#   --nv-headers-ref REF  FFmpeg/nv-codec-headers git tag/ref (default: n12.2.72.0)
#   --link-dir DIR        Symlink verified ffmpeg/ffprobe(/ffplay) into DIR after self-checks pass
#   --jobs N              Parallel make jobs (default: nproc)
#   -h, --help            Show this help text
#
# Environment:
#   UPSTREAM_REPO         Git URL (default: https://github.com/jellyfin/jellyfin-ffmpeg.git)
#   UPSTREAM_BRANCH       Git branch (default: jellyfin)
#   UPSTREAM_COMMIT_OVERRIDE  Override scripts/ffmpeg-bvc2/UPSTREAM_COMMIT
#   FFNVCODEC_REF         Default for --nv-headers-ref (default: n12.2.72.0)
#   FFNVCODEC_PREFIX      Optional existing nv-codec-headers prefix
#   MICROMAMBA            Path to micromamba binary (for --bootstrap-deps)
#   HTTP_PROXY / HTTPS_PROXY  Preserved as set for GitHub / conda-forge access.
set -euo pipefail

usage() {
    awk 'NR == 1 { next } /^#/ { sub(/^# ?/, ""); print; next } { exit }' "$0"
}

script_dir=$(cd "$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")" && pwd)
patch_dir=$script_dir/ffmpeg-bvc2

prefix=${HOME}/.local/opt/ffmpeg-bvc2
deps_dir=${HOME}/.local/opt/ffmpeg-bvc2-deps
bootstrap_deps=0
src_dir=
user_src_dir=0
keep_src=0
nv_headers_ref=${FFNVCODEC_REF:-n12.2.72.0}
link_dir=
jobs=$(nproc 2>/dev/null || echo 4)

while [ $# -gt 0 ]; do
    case $1 in
    --prefix)
        [ $# -ge 2 ] || { echo "--prefix needs a directory" >&2; exit 2; }
        prefix=$2; shift 2 ;;
    --prefix=*)
        prefix=${1#--prefix=}; shift ;;
    --deps-dir)
        [ $# -ge 2 ] || { echo "--deps-dir needs a directory" >&2; exit 2; }
        deps_dir=$2; shift 2 ;;
    --deps-dir=*)
        deps_dir=${1#--deps-dir=}; shift ;;
    --bootstrap-deps)
        bootstrap_deps=1; shift ;;
    --src-dir)
        [ $# -ge 2 ] || { echo "--src-dir needs a directory" >&2; exit 2; }
        src_dir=$2; user_src_dir=1; shift 2 ;;
    --src-dir=*)
        src_dir=${1#--src-dir=}; user_src_dir=1; shift ;;
    --keep-src)
        keep_src=1; shift ;;
    --nv-headers-ref)
        [ $# -ge 2 ] || { echo "--nv-headers-ref needs a git ref" >&2; exit 2; }
        nv_headers_ref=$2; shift 2 ;;
    --nv-headers-ref=*)
        nv_headers_ref=${1#--nv-headers-ref=}; shift ;;
    --link-dir)
        [ $# -ge 2 ] || { echo "--link-dir needs a directory" >&2; exit 2; }
        link_dir=$2; shift 2 ;;
    --link-dir=*)
        link_dir=${1#--link-dir=}; shift ;;
    --jobs)
        [ $# -ge 2 ] || { echo "--jobs needs an integer" >&2; exit 2; }
        jobs=$2; shift 2 ;;
    --jobs=*)
        jobs=${1#--jobs=}; shift ;;
    -h|--help)
        usage
        exit 0 ;;
    *)
        echo "unknown option: $1" >&2
        usage >&2
        exit 2 ;;
    esac
done

case $jobs in '' | 0 | *[!0-9]*) echo "--jobs must be a positive integer" >&2; exit 2 ;; esac

abs_path() {
    case $1 in
    /*) printf '%s\n' "$1" ;;
    *) printf '%s/%s\n' "$(pwd)" "$1" ;;
    esac
}

prefix=$(abs_path "$prefix")
deps_dir=$(abs_path "$deps_dir")
[ -n "$link_dir" ] && link_dir=$(abs_path "$link_dir")

if [ ! -f "$patch_dir/UPSTREAM_COMMIT" ]; then
    echo "missing $patch_dir/UPSTREAM_COMMIT" >&2
    exit 1
fi
shopt -s nullglob
patches=("$patch_dir"/*.patch)
shopt -u nullglob
if [ ${#patches[@]} -eq 0 ]; then
    echo "no patch files found in $patch_dir" >&2
    exit 1
fi

upstream_repo=${UPSTREAM_REPO:-https://github.com/jellyfin/jellyfin-ffmpeg.git}
upstream_branch=${UPSTREAM_BRANCH:-jellyfin}
upstream_commit=${UPSTREAM_COMMIT_OVERRIDE:-$(tr -d '[:space:]' < "$patch_dir/UPSTREAM_COMMIT")}
if [ -z "$upstream_commit" ]; then
    echo "empty UPSTREAM_COMMIT" >&2
    exit 1
fi

for cmd in git make; do
    command -v "$cmd" >/dev/null || { echo "$cmd is required on PATH" >&2; exit 1; }
done
if ! command -v gcc >/dev/null && ! command -v cc >/dev/null; then
    echo "a C compiler (gcc or cc) is required on PATH" >&2
    exit 1
fi

resolve_micromamba() {
    if [ -n "${MICROMAMBA:-}" ] && [ -x "$MICROMAMBA" ]; then
        printf '%s\n' "$MICROMAMBA"
        return 0
    fi
    if command -v micromamba >/dev/null 2>&1; then
        command -v micromamba
        return 0
    fi
    if [ -x "$HOME/.local/opt/micromamba/bin/micromamba" ]; then
        printf '%s\n' "$HOME/.local/opt/micromamba/bin/micromamba"
        return 0
    fi
    return 1
}

if [ "$bootstrap_deps" -eq 1 ]; then
    mamba=$(resolve_micromamba) || {
        echo "micromamba not found; install micromamba or provide system build dependencies without --bootstrap-deps" >&2
        exit 1
    }
    if [ -z "${MAMBA_ROOT_PREFIX:-}" ]; then
        mamba_home=$(cd "$(dirname "$mamba")/.." && pwd)
        if [ -d "$mamba_home/pkgs" ]; then
            export MAMBA_ROOT_PREFIX=$mamba_home
        fi
    fi
    dep_pkgs=(pkg-config nasm openssl zlib x264 x265 sdl2 libass freetype fribidi fontconfig harfbuzz)
    if [ -d "$deps_dir/conda-meta" ]; then
        echo "==> Updating build dependencies in $deps_dir"
        "$mamba" install -y -p "$deps_dir" -c conda-forge "${dep_pkgs[@]}"
    else
        echo "==> Installing build dependencies into $deps_dir"
        mkdir -p "$(dirname "$deps_dir")"
        "$mamba" create -y -p "$deps_dir" -c conda-forge "${dep_pkgs[@]}"
    fi
fi

# Never install conda-forge's ffmpeg inside --deps-dir: stale libav* headers break source builds.
if compgen -G "$deps_dir/conda-meta/ffmpeg-*.json" >/dev/null 2>&1; then
    echo "error: $deps_dir contains an ffmpeg package whose headers will conflict with source build" >&2
    exit 1
fi

work_dir=$(mktemp -d)
cleanup() {
    if [ "$keep_src" -eq 0 ]; then
        rm -rf "$work_dir"
    else
        echo "kept work directory: $work_dir"
    fi
}
trap cleanup EXIT

if [ -n "$src_dir" ]; then
    src_dir=$(abs_path "$src_dir")
else
    src_dir=$work_dir/src
fi

extra_cflags=""
extra_ldflags=""
extra_libs=""

if [ -d "$deps_dir" ]; then
    [ -d "$deps_dir/bin" ] && export PATH="$deps_dir/bin:$PATH"
    [ -d "$deps_dir/lib/pkgconfig" ] && export PKG_CONFIG_PATH="$deps_dir/lib/pkgconfig${PKG_CONFIG_PATH:+:$PKG_CONFIG_PATH}"
    [ -d "$deps_dir/include" ] && extra_cflags="$extra_cflags -I$deps_dir/include"
    if [ -d "$deps_dir/lib" ]; then
        extra_ldflags="$extra_ldflags -L$deps_dir/lib -Wl,-rpath,$deps_dir/lib -Wl,-rpath-link,$deps_dir/lib"
    fi
    # When conda-forge headers shadow glibc <iconv.h>, libiconv symbols use libiconv_* and need -liconv.
    if [ -f "$deps_dir/include/iconv.h" ] && compgen -G "$deps_dir/lib/libiconv.*" >/dev/null 2>&1; then
        extra_libs="$extra_libs -liconv"
    fi
fi

if [ -n "${FFNVCODEC_PREFIX:-}" ] && [ -d "${FFNVCODEC_PREFIX}/lib/pkgconfig" ]; then
    export PKG_CONFIG_PATH="${FFNVCODEC_PREFIX}/lib/pkgconfig${PKG_CONFIG_PATH:+:$PKG_CONFIG_PATH}"
    [ -d "${FFNVCODEC_PREFIX}/include" ] && extra_cflags="$extra_cflags -I${FFNVCODEC_PREFIX}/include"
fi

for tool in pkg-config; do
    command -v "$tool" >/dev/null || { echo "$tool not found (use --bootstrap-deps or install it)" >&2; exit 1; }
done
if ! command -v nasm >/dev/null && ! command -v yasm >/dev/null; then
    echo "nasm or yasm is required (use --bootstrap-deps or install it)" >&2
    exit 1
fi

if ! pkg-config --exists ffnvcodec 2>/dev/null; then
    nv_src=$work_dir/nv-codec-headers-src
    nv_prefix=$work_dir/nv-codec-headers
    echo "==> Fetching nv-codec-headers ($nv_headers_ref)"
    git clone --depth 1 --branch "$nv_headers_ref" https://github.com/FFmpeg/nv-codec-headers.git "$nv_src"
    make -C "$nv_src" install PREFIX="$nv_prefix"
    export PKG_CONFIG_PATH="$nv_prefix/lib/pkgconfig${PKG_CONFIG_PATH:+:$PKG_CONFIG_PATH}"
    extra_cflags="$extra_cflags -I$nv_prefix/include"
fi

echo "==> Upstream: $upstream_repo ($upstream_branch @ $upstream_commit)"
if [ "$user_src_dir" -eq 1 ]; then
    if [ -e "$src_dir" ]; then
        if [ -d "$src_dir" ] && [ -z "$(ls -A "$src_dir")" ]; then
            git clone --filter=blob:none --branch "$upstream_branch" "$upstream_repo" "$src_dir"
        elif git -C "$src_dir" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
            if [ -n "$(git -C "$src_dir" status --porcelain)" ]; then
                echo "error: --src-dir $src_dir has uncommitted changes or untracked files; clean it first or omit --src-dir" >&2
                exit 1
            fi
        else
            echo "error: --src-dir $src_dir exists and is neither empty nor a Git worktree; refusing to overwrite" >&2
            exit 1
        fi
    else
        mkdir -p "$(dirname "$src_dir")"
        git clone --filter=blob:none --branch "$upstream_branch" "$upstream_repo" "$src_dir"
    fi
    git -C "$src_dir" fetch --depth 1 origin "$upstream_commit" 2>/dev/null || git -C "$src_dir" fetch origin "$upstream_commit"
    git -C "$src_dir" checkout "$upstream_commit"
else
    if [ ! -d "$src_dir/.git" ]; then
        rm -rf "$src_dir"
        mkdir -p "$(dirname "$src_dir")"
        git clone --filter=blob:none --branch "$upstream_branch" "$upstream_repo" "$src_dir"
    fi
    git -C "$src_dir" fetch --depth 1 origin "$upstream_commit" 2>/dev/null || git -C "$src_dir" fetch origin "$upstream_commit"
    git -C "$src_dir" checkout --force "$upstream_commit"
    git -C "$src_dir" clean -fdx -q
fi

for p in "${patches[@]}"; do
    echo "==> Applying $(basename "$p")"
    ( cd "$src_dir" && git apply --3way --verbose "$p" )
done

cd "$src_dir"
chmod +x ./configure

echo "==> Verifying bvc2 patch wiring"
grep -q 'cbs_bvc2' configure
grep -q 'bvc2_decoder_select' configure
grep -q 'CONFIG_BVC2_DECODER' libavcodec/vvc/Makefile
grep -q 'ff_bvc2_decoder' libavcodec/vvc/dec.c
grep -q 'ff_bvc2_decoder' libavcodec/allcodecs.c
grep -q 'ff_cbs_type_bvc2' libavcodec/cbs_h266.c
grep -q 'AV_CODEC_ID_BVC2' libavcodec/codec_id.h
grep -q 'AV_CODEC_ID_BVC2' libavformat/isom_tags.c

config_flags=(
    "--prefix=$prefix"
    "--extra-version=bvc2"
    "--disable-doc"
    "--disable-debug"
    "--enable-gpl"
    "--enable-version3"
    "--enable-static"
    "--disable-shared"
    "--enable-network"
    "--enable-openssl"
)

have_ffnvcodec=0
if pkg-config --exists ffnvcodec 2>/dev/null; then
    config_flags+=("--enable-ffnvcodec" "--enable-nvenc")
    have_ffnvcodec=1
    echo "ffnvcodec: $(pkg-config --modversion ffnvcodec)"
fi

if pkg-config --exists x264 2>/dev/null; then
    config_flags+=("--enable-libx264")
    echo "x264: $(pkg-config --modversion x264)"
fi

if pkg-config --exists x265 2>/dev/null; then
    config_flags+=("--enable-libx265")
    echo "x265: $(pkg-config --modversion x265)"
fi

sub_missing=0
for dep in freetype2 fribidi fontconfig harfbuzz libass; do
    if ! pkg-config --exists "$dep" 2>/dev/null; then
        sub_missing=1
        break
    fi
done
if [ "$sub_missing" -eq 0 ]; then
    config_flags+=("--enable-libfreetype" "--enable-libfribidi" "--enable-libfontconfig" "--enable-libharfbuzz" "--enable-libass")
    echo "libass: $(pkg-config --modversion libass)"
fi

if pkg-config --exists sdl2 2>/dev/null; then
    echo "sdl2: $(pkg-config --modversion sdl2) (ffplay enabled)"
else
    config_flags+=("--disable-ffplay")
    echo "sdl2: not found (--disable-ffplay)"
fi

extra_cflags=${extra_cflags# }
extra_ldflags=${extra_ldflags# }
extra_libs=${extra_libs# }
[ -n "$extra_cflags" ] && config_flags+=("--extra-cflags=$extra_cflags")
[ -n "$extra_ldflags" ] && config_flags+=("--extra-ldflags=$extra_ldflags")
[ -n "$extra_libs" ] && config_flags+=("--extra-libs=$extra_libs")

echo "==> Configuring FFmpeg"
./configure "${config_flags[@]}"

if ! grep -q '^CONFIG_BVC2_DECODER=yes' ffbuild/config.mak; then
    echo "error: CONFIG_BVC2_DECODER=yes missing from ffbuild/config.mak" >&2
    exit 1
fi
if ! grep -q '^CONFIG_HTTPS_PROTOCOL=yes' ffbuild/config.mak; then
    echo "error: CONFIG_HTTPS_PROTOCOL=yes missing from ffbuild/config.mak" >&2
    exit 1
fi

verify_ffmpeg_bins() {
    local ff_bin=$1
    local fp_bin=$2
    "$ff_bin" -version >/dev/null
    "$fp_bin" -version >/dev/null

    local decoders protocols filters bsfs encoders
    decoders=$("$ff_bin" -hide_banner -decoders)
    protocols=$("$ff_bin" -hide_banner -protocols)
    filters=$("$ff_bin" -hide_banner -filters)
    bsfs=$("$ff_bin" -hide_banner -bsfs)
    encoders=$("$ff_bin" -hide_banner -encoders)

    grep -qE '\bbvc2\b' <<<"$decoders" || { echo "error: bvc2 decoder missing" >&2; exit 1; }
    grep -qE '\bvvc\b' <<<"$decoders" || { echo "error: vvc decoder missing" >&2; exit 1; }
    grep -qE '\bhttps\b' <<<"$protocols" || { echo "error: https protocol missing" >&2; exit 1; }
    for flt in setparams setsar scale crop aresample apad atrim; do
        grep -qE "\b${flt}\b" <<<"$filters" || { echo "error: required filter '$flt' missing" >&2; exit 1; }
    done
    grep -qE '\bhevc_metadata\b' <<<"$bsfs" || { echo "error: required bsf 'hevc_metadata' missing" >&2; exit 1; }
    grep -qE '\b(hevc_nvenc|libx265|libx264)\b' <<<"$encoders" || { echo "error: no usable HEVC/H.264 encoder built" >&2; exit 1; }
    if [ "$have_ffnvcodec" -eq 1 ]; then
        grep -qE '\bhevc_nvenc\b' <<<"$encoders" || { echo "error: ffnvcodec was detected but hevc_nvenc is missing" >&2; exit 1; }
    fi
}

echo "==> Building with $jobs job(s)"
make -j"$jobs"

echo "==> Verifying staged binaries in $src_dir before install"
verify_ffmpeg_bins "$src_dir/ffmpeg" "$src_dir/ffprobe"

make install

echo "==> Verifying installed binaries in $prefix/bin"
ff_bin=$prefix/bin/ffmpeg
fp_bin=$prefix/bin/ffprobe
verify_ffmpeg_bins "$ff_bin" "$fp_bin"

if [ -n "$link_dir" ]; then
    mkdir -p "$link_dir"
    ln -sfn "$ff_bin" "$link_dir/ffmpeg"
    ln -sfn "$fp_bin" "$link_dir/ffprobe"
    if [ -x "$prefix/bin/ffplay" ]; then
        ln -sfn "$prefix/bin/ffplay" "$link_dir/ffplay"
    fi
    echo "==> Linked binaries into $link_dir"
fi

echo "==> Done: $("$ff_bin" -version | head -n 1)"
