# openhongguo-cli

openhongguo-cli 是 openhongguo 的命令行工具，命令名是 `ohg`。它可以搜索、浏览、播放和下载红果短剧。

所有命令都使用匿名设备。命令不需要登录。

> **免责声明**：本仓库的所有内容仅供学习和参考之用，禁止用于商业用途。使用前请阅读[完整的免责声明](../README.md#免责声明)。使用本仓库的内容即表示您同意其所有条款和条件。

术语的含义见[根目录 README 的术语表](../README.md#术语)。

## 安装

如果要安装 `ohg`，执行以下步骤：

1. 取得 `ohg`。任选一种方式：

   | 方式 | 说明 |
   |---|---|
   | 下载二进制 | 从 [GitHub Releases](https://github.com/beilunyang/openhongguo/releases) 下载对应平台的 `openhongguo-cli_*` 压缩包。macOS 上解压后执行一次 `xattr -d com.apple.quarantine ohg` |
   | `go install` | `go install github.com/beilunyang/openhongguo/cmd/ohg@latest`。需要 Go 1.22 或更高版本 |
   | 从源码构建 | `go build -o bin/ohg ./cmd/ohg`。需要 Go 1.22 或更高版本 |

2. 安装外部程序。下表列出各用途需要的程序。

   | 用途 | 需要的程序 |
   |---|---|
   | 播放 | `mpv`（推荐）、`ffplay` 或 `vlc` 中的一个。在 macOS 上，如果三个都没有，`ohg` 使用系统的 `open` |
   | 解密加密分集 | `mpv` 和 `ffplay` 可以自己解密。用 `vlc` 或 `open` 播放时，以及下载时，需要 `ffmpeg` |
   | `bytevc2`（`bvc2`）分集 | 需要打过 `bvc2` 解码补丁的定制 `ffmpeg`（以及可用的 `hevc_nvenc`、`libx265` 或 `libx264` 编码器）；参见 [定制 FFmpeg 构建指南](../scripts/ffmpeg-bvc2/README.md) |
   | HTTPS | 系统的 CA 证书。精简版 Linux 镜像需要安装 `ca-certificates` |

   在 macOS 上，用 Homebrew 安装：

   ```sh
   brew install mpv ffmpeg
   ```

   在 Debian 和 Ubuntu 上，用 apt 安装：

   ```sh
   apt install mpv ffmpeg ca-certificates
   ```

## 用法

下文假设 `ohg` 在 `PATH` 中。完整的参数见 `ohg --help`。

### 搜索与播放

| 命令 | 作用 |
|---|---|
| `ohg search 全球死考` | 搜索短剧。输出短剧 ID、剧名和集数 |
| `ohg play 全球死考第一季` | 按剧名播放第 1 集。使用最匹配的结果 |
| `ohg play 全球死考 --pick` | 列出搜索结果。选择一部短剧后播放 |
| `ohg play 7675400266065136665 --episode 5 --autoplay` | 从第 5 集开始连续播放 |
| `ohg continue` | 续播最近看的短剧 |
| `ohg download 全球死考第一季 --episodes 1-20 --jobs 4` | 用 4 个并发下载第 1～20 集 |
| `ohg history` | 显示观看记录 |

播放时，`ohg` 不把分集写入磁盘，一边下载一边播放。各播放器的行为如下：

| 播放器 | 解密方式 | 拖动进度 |
|---|---|---|
| `mpv`、`ffplay` | 播放器自己解密 | 可以 |
| `vlc` | 读取 `ffmpeg` 解密后的数据流 | 不可以 |
| `open`、`xdg-open` | 先把分集解密到临时文件。播放结束后删除临时文件 | 取决于系统的播放器 |

`--autoplay` 在一集播放结束后播放下一集。`ohg` 提前取得下一集的地址。

以下任一情况发生时，连续播放停止：

- 最后一集播放结束。
- 你关闭播放器，而分集没有播放结束。
- 你按 Ctrl-C。
- 连续 3 集不能用匿名设备播放。

如果一集不能用匿名设备播放，`ohg` 跳过这一集。

在 mpv 中，按 `>` 播放下一集，按 `<` 播放上一集。

如果主 CDN 地址播放失败，`ohg` 使用备用地址再试一次。

`ohg` 用以下方法判断一集是否播放结束：

| 播放器 | 判断方法 |
|---|---|
| mpv | 脚本报告结束原因 |
| ffplay | 最后的播放位置是否接近结尾 |
| 其他播放器 | 播放器退出即为播放结束 |

### 观看记录与续播

每次播放，`ohg` 保存一条记录：剧名、集数、是否播放结束、停止的位置（秒）。记录保存在配置目录的 `history.json` 中，文件权限是 0600。

| 命令或参数 | 作用 |
|---|---|
| `play <短剧> --resume` | 如果上次的分集没有播放结束，从停止位置前 3 秒继续播放。如果已经播放结束，播放下一集 |
| `continue [play 的参数]` | 续播最近看的短剧。与 `play <最近的短剧> --resume` 相同 |

> **注意**：使用 `--url`、`--json`、`--download` 或 `--preview` 时，`ohg` 不保存记录。

### 下载

`download` 把每一集保存为 `<目录>/第NNN集.mp4`。目录名的默认值是剧名。

下面的示例中，`SERIES_ID` 取自有权下载的剧集详情链接。不带 `--episodes` 时下载全剧，并按集号合并成 `<目录>/全集.mp4`，保留各集文件。传入红果详情链接、剧集 ID 或剧名，行为相同。合并需要同一套 FFmpeg 提供的 `ffmpeg` 和 `ffprobe`。合并严格按集号顺序进行。视频直接复制，画质不变。音频逐集解码，补齐或截断到该集视频的长度，再统一编码为 192 kb/s 的 AAC-LC。这样接缝处画面帧距均匀、音频不断，每集音画对齐，也能合并同一部剧里 HE-AACv2 与 AAC-LC 混用的分集。直接复制 AAC 音频做不到无缝：每集开头的编码器预滚只靠该集自己的 edit list 跳过，拼接后会在每个接缝重放。

```sh
ohg download "https://hongguoduanju.com/detail?series_id=${SERIES_ID}"
```

用 `--episodes` 只下载选中的集。加上 `--merge FILE.mp4` 可将选集或全剧写入指定路径，相对路径从当前工作目录算起。加上 `--merge-name 名称` 则写入 `<目录>/名称.mp4`，代替 `全集.mp4`，名称末尾的 `.mp4` 可省略；分集改存到 `<目录>/名称/`，这样几季可以共用同一个 `--dir`，见下文。名称只能是文件名，不能含 `/ \ : * ? " < > |`、控制字符，首尾也不能有空格或点。加上 `--no-merge` 则只保存分集，不生成合并文件。这三个选项互斥。合并超过 150 集时，每 150 集生成一个文件，文件名后缀为集号范围，例如 `全集_第001-150集.mp4`、`全集_第151-300集.mp4`。例如：

```sh
ohg download "https://hongguoduanju.com/detail?series_id=${SERIES_ID}" --episodes 1-3 --merge '前3集.mp4'
```

只下载分集时（指定 `--episodes` 但不加 `--merge`，或加 `--no-merge`），目录缺号或某集不可用，工具会继续下载其余选集，并在结束时列出缺集。要求合并时，工具先核对选集目录，有缺号或不可播放的分集就不下载任何分集并报错；全剧含付费等不可播放分集时，用 `--no-merge` 下载其余分集。核对通过后复用已下载的分集。各集的流布局和视频编码配置必须一致，音频格式可以不同，统一按第一集的采样率和声道布局输出。目录提供分集时长时，视频轨比目录标注短超过 1 秒就会停止合并，报告集号及两种时长，并保留源文件。选集全部就绪后才生成合并文件。已存在的合并文件视为已完成，其中的分集不再下载和合并，因此中断后重跑只处理未完成的部分。全部合并文件都已存在时报错退出。

加上 `--delete-episodes`，合并结果先写入临时文件并逐集校验，通过后才发布为合并文件，再删除它包含的分集。因此盘上的合并文件都已通过校验，中断后重跑会重新合并和校验。校验内容：成片视频包与各集逐包比对数据和顺序；每个视频包的时间戳与该集在成片中的位置相差不超过 1 毫秒；成片音频完整解码无报错，长度与画面一致。合并只保留一条视频和一条音频，分集若还有备用音轨、字幕等其他流，删除会丢失这些流，因此直接报错。任一项不通过就报错退出，不发布合并文件，也不删除分集。没有合并时，此选项不起作用。

下载时，`ohg` 先写入 `.part` 文件，完成后才发布 `.mp4`。再次运行同一命令会跳过已有分集。两个进程同时写入同一集时，保留先完成的文件。文件系统支持文件锁时，再次运行还会清理进程异常退出留下的分集临时文件。此外，`ohg` 会在落盘前校验完整性：`ffmpeg` 在流中途断开或解复用报错时会立即中止（`-xerror`），且当目录提供了分集时长（并安装了 `ffprobe`）时，会在发布 `.part` 前核对视频轨时长不短于目录标注；任一校验失败会自动回退尝试备用 CDN 地址或清理残缺 `.part`，避免截断文件留存磁盘。当某集仅提供 `bytevc2` 流时，若已安装带 `bvc2` 解码器的定制 `ffmpeg`，`ohg` 会自动将其解密并转码为标准 HEVC/H.264 MP4（优先 `hevc_nvenc`，备选 `libx265`、`libx264`）；定制构建方法见 [scripts/ffmpeg-bvc2/README.md](../scripts/ffmpeg-bvc2/README.md)。

如果播放接口一度返回空正文，随后有分集成功下载，`download` 会用同一匿名档案补试先前受影响的分集。跳过本地文件不算接口恢复。下载结束时会列出仍缺少的集号。如果这些分集均因匿名播放响应为空而缺失，退出码为 3。

加上 `--retry-for 45m`，可以在一轮结束仍然只收到空响应时，给播放接口留出恢复时间。等待期间每次只尝试一个缺集，成功下载后再补其余分集。默认等待时长为零。中断或到期后保留已完成的文件，补齐后才合并。

```sh
ohg download "https://hongguoduanju.com/detail?series_id=${SERIES_ID}" --jobs 1 --retry-for 45m
```

如果只下载一集，也可以用 `play <短剧> --episode N --download PATH`。

#### 自动重跑直到下完

`scripts/download-series.sh` 反复执行 `ohg download`，直到全部分集保存并合并。第一个参数是剧集（详情链接、剧 ID 或剧名），第二个参数是合并文件名，两者都必填，且要写在所有选项之前。其余参数原样传给 `ohg download`：

```sh
scripts/download-series.sh "https://hongguoduanju.com/detail?series_id=${SERIES_ID}" 第7季 --dir /mnt/d/Videos/某剧
```

- 合并文件名经 `--merge-name` 传给 `ohg`，生成 `<目录>/第7季.mp4`，超过 150 集时生成 `第7季_第001-150集.mp4` 等分段文件。带 `--episodes` 时只合并选中的集。不能再加 `--merge` 或 `--no-merge`。
- 分集、下载临时文件和无损处理或重编码留下的 `originals/` 都放在这一季自己的 `<目录>/第7季/` 里。所以几季可以反复下载到同一个 `--dir`：彼此的分集、合并文件和 `originals/` 互不复用，上一季中断或保留分集也不影响下一季。合并并删除分集后，该目录变空就自动删除；保留分集或留有 `originals/` 时保留。
- 直接放在 `<目录>` 下的旧版分集不会被复用，会重新下载到子目录。

- 每轮失败后等待 60 秒再试，等待时间逐轮翻倍，最长 900 秒。默认不限轮数，可用 `MAX_ATTEMPTS` 限制。
- 参数错误（退出码 2）时立即停止。分集视频格式不一致（`cannot stream-copy ...`）时，脚本先对这一季的分集目录（例如 `<目录>/第7季`）运行 `scripts/normalize-episodes.sh`，不重编码、无损地让分集可以合并；它判定必须重编码（退出码 3，分集未改动）时，才改为运行 `scripts/reencode-episodes.sh`。两者都把原片保留在 `<目录>/第7季/originals/` 中，并立即再跑一轮 `ohg download` 完成合并。设 `NORMALIZE=none` 跳过无损步骤直接重编码。其他合并步骤出错时立即停止，例如分集比目录时长短、合并校验未通过、无损处理或重编码失败、处理后仍无法拷贝合并。这些错误来自已下载的本地文件，重跑不能解决。
- 默认加上 `--delete-episodes`：每个合并文件校验通过后删除对应分集。设 `KEEP_EPISODES=1` 保留分集。
- 全部合并文件都已存在时立即停止，不再下载。
- 带 `--pick` 时只在启动时选一次，之后每轮都用选中的剧 ID。
- 带 `--new-device` 时只在第一轮之前换一次匿名设备（等同 `ohg device reset`），之后各轮沿用新设备。每集都报 `anonymous response was empty` 时用它：`ohg download` 不会自己换设备，重跑多少轮也救不回被服务端拒绝的设备。
- 脚本收到 Ctrl-C 或 `kill` 时，会把信号转发给正在运行的下载、无损处理或重编码，然后退出。
- 默认清除 `http_proxy` 等代理变量，所有请求直连。设 `KEEP_PROXY=1` 保留代理。
- 直连要求 `ffmpeg` 能自行解析域名。完全静态链接的 glibc 版 FFmpeg（例如 johnvansickle.com 的构建）解析 DNS 时会段错误。应改用动态链接的版本，例如发行版软件包或 conda-forge 的 `ffmpeg`。

#### 视频格式不一致时无损处理

合并直接拷贝视频包，各集的帧尺寸和解码参数集必须一致。同一部剧可能来自两套母版，例如部分集是 1920×1080，部分集是 1918×1080。两套 HEVC 母版往往只差几个像素：两者都按 1920 宽编码，1918 那套只是在 SPS 的裁剪窗口（conformance window）里裁掉右边 2 列。这种情况不必重编码：

```sh
scripts/normalize-episodes.sh 下载目录
```

- 只改参数集（VPS/SPS/PPS），每一帧的编码数据逐比特保留，画质和码率与原片相同。
- 用 `hevc_metadata` 改写 SPS 的裁剪窗口，所有分集统一裁到目录里最小的帧尺寸（`originals/` 里已合并的集也参与统计）。保留原有的左、上裁剪，多出的部分从右边和底部裁掉，画面不移动。
- 裁剪后参数集已经完全一致时，分集保持 `hvc1`，合并文件与普通合并相同；本来就符合目标的分集不改动。
- 裁剪后参数集仍不一致时（例如个别集按 1928 宽编码，或编码参数不同），每集都用 `hevc_mp4toannexb` 在每个 IRAP 帧前带上自己的 VPS/SPS/PPS，并标为 `hev1`。合并时 `ohg` 接受参数集不同的 `hev1` 分集，但要求每集首帧都带有参数集，否则仍报 `cannot stream-copy`；合并文件也标为 `hev1`，解码器在每集第一帧切换参数集。实测 FFmpeg 软解和 NVDEC 硬解的结果都与各集逐帧一致；基于 FFmpeg 的播放器（如 mpv）同理。Apple 的 QuickTime 和 Safari 不支持 `hev1`。
- 每集处理完先核对：各流包数、视频起始时间和时长不变；`hev1` 时首帧前带有 SPS；解码出的每一帧与原片按同样方式裁剪后逐帧 MD5 一致。全部通过后才把原片移到 `下载目录/originals/`，再放入新文件。
- 原片在 `originals/`、目录中的文件已是目标尺寸、标签和参数集的集视为已完成，中断后重跑只处理剩下的集。目录中的文件是别的内容时（例如 `reencode-episodes.sh` 的重编码结果），从原片重新生成，替换掉重编码文件。
- 退出码 3 表示只改参数集解决不了，此时不改动任何分集：编码格式、像素格式（只支持 yuv420p）、时间基或流布局不同，帧尺寸相差超过 `MAX_CROP`（默认 16 像素），或需要 `hev1` 时各集的解码图像缓冲或重排序深度不同（FFmpeg 在这种切换点附近会给帧打错时间戳）。这时改用下面的重编码。
- 通过 `scripts/download-series.sh` 下载时会自动调用该脚本并紧接着合并；直接调用 `ohg download` 时手动运行，完成后重跑原来的下载命令即可合并。合并成片确认没有问题后，自行删除 `originals/`。
- 环境变量：`JOBS` 设同时处理的集数，默认 4；`MAX_CROP` 设任一方向最多裁掉的像素数，默认 16。

#### 视频格式不一致时重编码

`normalize-episodes.sh` 退出码为 3 时才需要重编码，例如两套母版的帧率不同，或尺寸差得太多。这时合并报 `cannot stream-copy ...: their stream formats differ`。只重编码不一致的那些集不够，因为别的编码器生成的参数集不可能和原片逐字节相同。所以要用同一组参数重编码全部分集：

```sh
scripts/reencode-episodes.sh 下载目录
```

- 用 GPU（`hevc_nvenc`，preset p7、tune hq、CQ 24）重编码目录下全部 `第N集.mp4` 的视频。音频和其他流原样拷贝，合并时音频本来就会重编码。需要 NVIDIA 显卡，没有可用的 NVENC 时在改动任何分集前退出。
- 目标尺寸取目录里出现最多的帧尺寸，`originals/` 里已合并的集也参与统计，所以分批合并时目标不变。其余各集等比放大到能覆盖目标尺寸，再居中裁剪。1080×1922 的分集只裁掉底部 2 行，不做缩放。
- 每集重编码完成后，先核对各流帧数和视频时长是否与原片一致，再把原片移到 `下载目录/originals/`，然后放入新文件。原片已在 `originals/` 的集视为已完成，中断后重跑只处理剩下的集。只剩 `originals/` 里的原片、目录中已没有对应分集的，说明这集已经合并并被删除，也会跳过。全部完成后检查各集视频格式是否已经一致。
- 编码器会把帧率和色彩标签写进参数集，两套母版在这两项上也可能不同，例如部分集 25fps、部分集 30fps，或个别集没有色彩标签。
- 帧率以多数尺寸里的第一集为准，写进全部分集的 VPS/VUI 头。只改头部，时间戳原样保留，30fps 的集不丢帧，播放仍是 30fps。
- 色彩标签（原色、传输特性、矩阵、范围）以同一集为准；这一集缺少的标签，取其他集已有的值。没有矩阵或范围标签的分集直接标成目标值，不当作 BT.601 转换，避免颜色和相邻集不一致。带了不同矩阵或范围标签的分集会转换到目标值，这一步需要 FFmpeg 7.1 及以上，更早的版本不保证转换。原色和传输特性只改标签，不转换像素。
- 重编码是有损的：码率低的原片重编码后通常大好几倍，画质仍不如原片。能无损处理时 `scripts/download-series.sh` 不会走到这一步。
- 不要对已经无损处理过的目录运行本脚本：它会把带原片的分集当作已重编码而跳过。
- 用旧版脚本重编码过的目录，重跑时会把已完成的集视为完成，最后的格式检查会列出仍不一致的集。
- 通过 `scripts/download-series.sh` 下载时会自动调用该脚本并紧接着合并；直接调用 `ohg download` 时按上述命令手动运行，完成后重跑原来的下载命令即可合并。合并成片确认没有问题后，自行删除 `originals/`。
- 环境变量：`CQ` 设质量，数值越小画质越好、文件越大，默认 24；`JOBS` 设同时编码的集数，默认 3；`SIZE` 指定目标尺寸，例如 `1080x1920`（通过 `scripts/download-series.sh` 自动调用时同样生效）。

### 弹幕

| 命令 | 作用 |
|---|---|
| `ohg danmaku 全球死考第一季` | 列出第 1 集的弹幕。每行是出现时间和内容，按时间排序 |
| `ohg danmaku 7675400266065136665 --episode 5 --json` | 以 JSON 输出第 5 集的弹幕，带毫秒时间、点赞数和发送时间 |

`danmaku` 翻完一集的全部弹幕再输出，最后在标准错误输出条数。弹幕不带发送者的身份。

> **注意**：服务端只下发一部分弹幕，不同的匿名设备拿到的条数也不一样。服务端给出总数时，`ohg` 一并输出，它通常比列出的条数多得多。

### 浏览与发现

| 命令 | 作用 |
|---|---|
| `ohg discover --channel 电影` | 显示频道首页。默认频道是“推荐” |
| `ohg discover --channel 漫剧 --all` | 按游标翻页，删除跨页重复的短剧 |
| `ohg search 末世 --all --pages 3` | 搜索结果翻页 |
| `ohg search 奇幻 --filter 真人剧,影视剧` | 只显示指定的类型。只用于“综合”分类 |
| `ohg info 7690184933037329432` | 显示短剧的元数据 |
| `ohg info 7675400266065136665 7683373426689461273` | 一次读取多部短剧 |
| `ohg episodes 7690184933037329432` | 显示分集列表。不能播放的分集标为 locked |
| `ohg seasons 7675400266065136665` | 显示多季短剧的所有季 |
| `ohg related 7690184933037329432` | 显示推荐的短剧 |
| `ohg suggest 末世` | 显示搜索联想词 |
| `ohg hot` | 显示热搜 |
| `ohg new` | 显示上新日历 |
| `ohg new --date 20261026` | 显示指定日期的上新 |
| `ohg person 3358342267023107` | 显示演员主页和作品 |
| `ohg cues` | 显示搜索框中的提示词 |

各命令的补充说明如下：

| 命令 | 说明 |
|---|---|
| `search --filter` | 可选的类型：真人剧、漫剧、AI 剧、影视剧、未看过 |
| `info` | 输出类型、状态、角标、热度和标签。如果短剧改编自小说，输出多一行 `novel`。如果给出多个 ID，每 10 部短剧发送一个请求 |
| `seasons` | 列出所有季，包括已经预告但还没有分集的季 |
| `related` | 匿名设备得到通用的“更多好剧”。结果与这部短剧无关 |
| `hot` | 输出“猜你想搜”、短剧热搜榜、漫剧热搜榜和热点话题榜。每个榜只包含页面上显示的条目 |
| `new` | 输出当天已经上线和即将上线的短剧，以及上线时间、热度或预约人数。输出中的 `dates` 是前后 7 天中可以选择的日期。用 `--cursor` 翻页 |
| `person` | ID 来自演员榜的第二列。用 `--cursor` 显示更多作品 |
| `cues` | 搜索框中滚动的提示词，例如“书名 / 主角 / 作者”。它不是热搜 |

### 排行榜与筛选

| 命令 | 作用 |
|---|---|
| `ohg rank --shorts` | 显示“全部”内容的“推荐榜”（默认） |
| `ohg rank --shorts --content human --board human_new_rank` | 显示真人剧的新剧榜 |
| `ohg rank --shorts --cursor <上一页的 cursor>` | 显示下一页 |
| `ohg filter --panel --genre comic_series` | 显示筛选面板 |
| `ohg filter --genre comic_series --filter category_dim_theme=cate_7 --filter sort=hot_score` | 筛选“漫剧 · 玄幻 · 最高热度” |
| `ohg filter --cursor <上一页的 cursor>` | 显示下一页 |

`rank --shorts` 先输出内容类型和榜单目录，然后按页面顺序列出短剧。榜单目录列出每种内容可以选择的榜单。

| 游标 | 包含的信息 |
|---|---|
| `rank --shorts` 的游标 | 内容和榜单 |
| `filter` 的游标 | 筛选条件 |

`filter --panel` 列出每个筛选维度的 KEY 和可选值。维度与体裁有关。

排行榜的名次使用页面顺序。

> **注意**：
>
> - 服务端插入“平台推荐”的推广位，标为 `promoted`。推广位使用下一行的名次。
> - “推荐榜”按个人兴趣排序，所以名次会重复。
> - 短剧榜单翻页时，游标包含已经显示的短剧。服务端删除这些短剧，所以各页之间不重复。

演员榜（`--content ranklist_celebrity`，包括剧星榜和星光榜）列出演员，不列出短剧。每一行包含以下内容：

1. 用户 ID。
2. 名字。
3. 人气或星光值。
4. 作品数等副标题。
5. 名次变化（up、down、same 或 new）。

用户 ID 可以直接传给 `ohg person`。演员榜按 offset 和 session 翻页。

### 小说与听书

下面的命令返回书（小说和听书），不返回短剧。

> **注意**：`play` 和 `download` 不接受书的 ID。

| 命令 | 作用 |
|---|---|
| `ohg category 68` | 显示分类的标签页：全部、男生、女生 |
| `ohg landing 68 --filter sort_by=76 --filter book_status=0` | 按排序方式和完结状态筛选分类中的书 |
| `ohg landing 68 --tab 1 --filter sub_category=515 --filter word_type=1 --cursor 10` | 按频道、子题材和字数筛选，并翻页 |
| `ohg rank` | 显示书城榜单 |
| `ohg rank --groups` | 显示书城榜单的类型 |
| `ohg rank --activity <id> --list <id>` | 显示活动榜单 |

| 命令 | 说明 |
|---|---|
| `landing` | 列出分类中的书。可以按排序方式、完结状态、频道、子题材和字数筛选。用 `--cursor` 翻页 |
| `rank` | 每个请求返回一批不同的书。名次只在当前页中有效 |
| `rank --activity` | 如果活动没有开放，活动榜单没有条目 |

## 配置

用环境变量配置 `ohg`。通常不需要设置这些变量。

| 环境变量 | 作用 |
|---|---|
| `OHG_CONFIG_DIR` | 配置目录。目录中保存设备档案 `anonymous.json` 和观看记录 `history.json` |
| `OHG_CENC_KEY` | 手动指定一集的内容密钥。通常不需要 |
| `OHG_API_ORIGIN` | 读取类接口的地址 |
| `OHG_REGISTER_ORIGIN` | 设备注册接口的地址 |
| `OHG_DISTRIBUTION_ORIGIN` | 短剧筛选（`/reading/distribution/`）和活动榜接口的地址 |
| `OHG_SIGNER_URL` | openhongguo-signer 签名服务的地址，例如 `https://signer.example.com`。设置后，请求签名交给签名服务，不再用内置的 Go 实现 |
| `OHG_SIGNER_TOKEN` | 签名服务的 token。服务端设置了 `SIGNER_TOKEN` 时才需要 |

内置的 Go 签名失效时（例如 App 升级后签名算法变化），可以部署签名服务（见 [signer/README.md](../signer/README.md)），再设置 `OHG_SIGNER_URL` 切过去。签名服务不可用时，`ohg` 不会回退到内置实现，而是报 `signer unavailable` 和服务给出的原因，退出码与其他「暂时不可用」的错误相同。

配置目录的默认值是 `<用户配置目录>/openhongguo`。在 macOS 上，它是 `~/Library/Application Support/openhongguo`。

第一次运行时，如果 `ohg` 找到旧名称的目录 `…/hgdrama`，它把目录中的两个文件复制到新目录。

接口地址的默认值与 App 相同：

| 环境变量 | 默认值 | 其他可用的值 |
|---|---|---|
| `OHG_API_ORIGIN` | `api5-normal-sinfonlinea.fqnovel.com` | `https://reading.snssdk.com`。这个地址不提供短剧筛选和活动榜 |
| `OHG_REGISTER_ORIGIN` | `log5-applog-lq.fqnovel.com` | `https://log.snssdk.com` |
| `OHG_DISTRIBUTION_ORIGIN` | 与 `OHG_API_ORIGIN` 的默认值相同 | — |

如果把 `OHG_API_ORIGIN` 改为 `reading.snssdk.com`，短剧筛选和活动榜仍然使用 `OHG_DISTRIBUTION_ORIGIN` 的地址。

`ohg` 自动处理以下失败：

| 失败 | `ohg` 的处理 |
|---|---|
| 限流或网络错误 | 等待一段时间后重试。默认最多尝试 3 次 |
| 服务端要求等待超过 10 秒 | 停止，并报告需要等待的时间 |
| 服务端拒绝匿名设备 | 批量下载保留当前匿名档案并报告失败。其他命令沿用 SDK 的设备恢复设置 |

## 匿名设备

| 命令 | 作用 |
|---|---|
| `ohg device show` | 显示当前的匿名设备 |
| `ohg device reset` | 注册一台新的匿名设备 |

除 `device` 外，任何命令都可以加 `--new-device`，先丢弃当前匿名设备再执行，命令的第一个请求会注册新设备。例如 `ohg download <剧> --new-device ...`。批量下载遇到空播放响应时保留原设备、不会自动换，服务端开始拒绝某台设备后（所有分集都报 `anonymous response was empty`，换剧也一样）需要用它或 `ohg device reset` 手动换。`--new-device` 不接受取值，写在 `--` 之后时按普通参数处理。

匿名设备在以下位置使用同一个手机型号：注册请求、每个请求的设备参数和 User-Agent。

| 项目 | 默认值 |
|---|---|
| 机型 | 小米 14（`23127PN0CC`，Android 14） |
| 渠道 | 小米商店（`xiaomi_8662_64`） |

机型保存在 `anonymous.json` 的 `device` 字段中。所以一个设备 ID 始终对应同一个机型。

## 平台

| 平台 | 测试情况 |
|---|---|
| macOS | 实际测试了 mpv 和 ffplay 播放 |
| Linux | 单元测试通过。实际测试了下载和解密 |
| Windows | 只做了交叉编译。`internal/media` 的测试用 `/bin/sh` 脚本模拟播放器，不能在 Windows 上运行 |
