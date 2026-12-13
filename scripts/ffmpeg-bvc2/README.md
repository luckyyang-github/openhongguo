# 定制版 `ffmpeg-bvc2` 构建与维护指南

本目录存放为 `ohg` 提供字节跳动 `bytevc2`（`bvc2`）视频流原生解封装与解码能力的 FFmpeg 补丁及版本锁定文件，配合仓库根目录的 [../build-ffmpeg-bvc2.sh](../build-ffmpeg-bvc2.sh) 可在任意 Linux 主机上按需复现构建。

## 为什么需要此定制构建

红果服务端会对部分剧集的分集下发 `bytevc2`（MP4 FourCC `bvc2`，配置盒 `bv2C`，基于 CENC `cenc-aes-ctr` 加密）视频流：

- 上游主线 `FFmpeg` 与发行版自带 `ffmpeg` 未将 `bvc2` 映射为解码器，解封装时视频轨会被标记为 `codec none`，导致 `-c copy -f mp4` 报错退出。
- `bytevc2` 底层码流复用标准 H.266/VVC 语法，但 `bv2C` 配置盒结构与标准 ISO `vvcC` 不同；通过引入 `AV_CODEC_ID_BVC2` 与专用的 `cbs_bvc2_split_fragment`，`ffmpeg` 即可直接走原生的 MP4 解封装、CENC 逐样本解密、时间戳保留与 `libavcodec/vvc` 解码管线。

## 文件说明与补丁来源

| 文件 | 作用 |
|---|---|
| `UPSTREAM_COMMIT` | 锁定的 `jellyfin/jellyfin-ffmpeg`（`jellyfin` 分支）上游提交哈希 |
| `0001-add-bvc2-decoder.patch` | 来自 `Librempeg`（提交 `c0984cae71` / `54e926c86b`，经 `wxyzh/ffmpeg-bvc2` 适配到 `jellyfin-ffmpeg`）的 107 行补丁，共改动 15 个文件 |
| `../build-ffmpeg-bvc2.sh` | 自动拉取源码、打补丁、编译安装、执行能力门禁检查并更新软链接的脚本 |

补丁核心改动点（用于上游升级时排错）：

1. `libavformat/isom_tags.c`：将 MP4 `bvc2` 四字码映射为 `AV_CODEC_ID_BVC2`。
2. `libavcodec/cbs_h266.c`：新增 `cbs_bvc2_split_fragment()` 与 `ff_cbs_type_bvc2`，跳过 `vvcC` 头解析直接按 4 字节大端长度前缀切分 NAL。
3. `libavcodec/vvc/dec.c`：将 `ff_cbs_init(&s->cbc, AV_CODEC_ID_VVC, avctx)` 改为 `avctx->codec_id`，并注册复用 `libavcodec/vvc/*` 的 `ff_bvc2_decoder`。

## 构建与安装步骤

### 1. 无 `root` 权限环境（使用 `micromamba` 自动准备用户态依赖，推荐 WSL/工作站）

要求系统已有 `gcc` / `make` / `git` 与 `micromamba`（`PATH` 或 `$HOME/.local/opt/micromamba/bin/micromamba`）：

```sh
bash scripts/build-ffmpeg-bvc2.sh \
    --bootstrap-deps \
    --link-dir "$HOME/.local/bin"
```

- 构建依赖安装到 `$HOME/.local/opt/ffmpeg-bvc2-deps`（**故意不安装 `ffmpeg` 包**，避免旧版 `libav*` 头文件污染源码编译）。
- 定制产物安装到 `$HOME/.local/opt/ffmpeg-bvc2`，自检门禁全部通过后才将 `$HOME/.local/bin/ffmpeg`、`ffprobe`（及 `ffplay`）软链接过去。

### 2. 已具备系统开发包环境（Ubuntu / Debian 示例）

若系统已通过 `apt` 安装 `build-essential git pkg-config nasm libssl-dev zlib1g-dev libx264-dev libx265-dev libass-dev libfreetype6-dev libfribidi-dev libfontconfig1-dev libharfbuzz-dev libsdl2-dev`，可直接省略 `--bootstrap-deps`：

```sh
bash scripts/build-ffmpeg-bvc2.sh --link-dir "$HOME/.local/bin"
```

### 3. 切换与回滚

若原本使用的独立 `ffmpeg` 位于其他前缀（例如 `$HOME/.local/opt/ffmpeg-env/bin`），构建过程不会改动原目录；需要回滚时只需重新指向原前缀即可：

```sh
ln -sfn "$HOME/.local/opt/ffmpeg-env/bin/ffmpeg"  "$HOME/.local/bin/ffmpeg"
ln -sfn "$HOME/.local/opt/ffmpeg-env/bin/ffprobe" "$HOME/.local/bin/ffprobe"
```

## 必选组件不变量

**切勿**为了压缩体积而向 `./configure` 传入 `--disable-everything` / `--disable-filters` / `--disable-bsfs`：

- `ohg` 下载、验证与 [../reencode-episodes.sh](../reencode-episodes.sh) 硬性依赖：`bvc2` 与 `vvc` 解码器、`https` 协议（`openssl`，避免静态 glibc DNS 段错误）、`setparams` / `setsar` / `scale` / `crop` / `aresample` / `apad` / `atrim` 滤镜、以及 `hevc_metadata` 码流过滤器（BSF）与至少一个可用编码器（优先 `hevc_nvenc`，备选 `libx265` / `libx264`）。
- 脚本在安装前会对构建产物执行强制门禁自检，通过后再安装、复检并更新 `--link-dir`；任何一项缺失都会中止且不会覆盖既有安装。

### NVENC 头文件版本与驱动兼容性

当编译环境缺少 `ffnvcodec` 时，脚本默认拉取 `FFmpeg/nv-codec-headers` 的 `n12.2.72.0`（NVENC API 12.2）：

- 过高版本的 `nv-codec-headers`（如要求 API 13.1）在较旧的 57x 驱动上运行会报 `Driver does not support the required nvenc API version`，导致硬件编码器不可用并回退到慢速软件编码。
- 如需调整版本，可通过 `--nv-headers-ref <tag>` 或环境变量 `FFNVCODEC_REF` 覆盖。

## 上游升级流程

1. 查看 `jellyfin/jellyfin-ffmpeg` 新目标提交并更新 `scripts/ffmpeg-bvc2/UPSTREAM_COMMIT`。
2. 使用保留源码模式试运行接线验证：
   ```sh
   bash scripts/build-ffmpeg-bvc2.sh --keep-src --prefix /tmp/ffmpeg-bvc2-test
   ```
3. 若 `git apply --3way` 冲突失败，按生成的 `.rej` 文件重点检查三个核心锚点：
   - `libavformat/isom_tags.c`（`ff_codec_movvideo_tags` 中 `bvc2` 条目上下文）
   - `libavcodec/cbs_h266.c`（`cbs_bvc2_split_fragment` 与 `ff_cbs_type_bvc2`）
   - `libavcodec/vvc/dec.c`（`ff_cbs_init` 的 `codec_id` 参数与 `ff_bvc2_decoder` 结构体）
4. 更新 `0001-add-bvc2-decoder.patch` 并重新执行构建及门禁验证，确认通过后合并提交。

## 许可说明

`0001-add-bvc2-decoder.patch` 移植自采用 **GPLv3** 协议的 [Librempeg](https://github.com/librempeg/librempeg)，且本构建启用了 `--enable-gpl --enable-version3`（含 `libx264`/`libx265`）。如需对外分发编译产物，须遵循 GPLv3 条款随附对应源码与补丁。
