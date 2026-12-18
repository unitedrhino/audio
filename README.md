# audio

<p align="center">
  <a href="README.md">简体中文</a> | <a href="README_en.md">English</a>
</p>

**纯 Go 的实时音频编解码与流式转码库——支持 G.711 / G.722 / G.726 / LPCM / Opus / AAC-LC 多格式转换，核心路径零 cgo、运行不依赖 FFmpeg 或 libopus。**

## audio 是什么

`audio` 是一组面向实时音视频场景（摄像头接入、RTC、流媒体网关）的纯 Go 音频编解码库。核心入口 [`transcode`](transcode/transcode.go) 把多种输入编码逐流组合转换为输出帧：输入支持 PCMA/PCMU、Opus、AAC、PCM（LPCM）、G.722、G.726-32 RTP、AAC-LATM，输出支持 PCMA/PCMU、Opus、AAC-LC。它只做逐帧编解码、采样率/声道转换与音频帧时钟（PTS），不感知 RTSP/RTP、SDP 或文件容器——协议封装由调用方完成。

不使用 cgo，`CGO_ENABLED=0` 可构建与测试；不启动 FFmpeg 子进程、不链接 FFmpeg 运行库（AAC 数值表的来源与许可说明见[许可](#许可与第三方组件说明)）。每个子包是有清晰边界的独立编解码器，也可脱离 `transcode` 单独使用。

解码正确性用**真实人声样例 + 独立参考解码**做逐字节对照验证：内置 CC0 人声语料（来源与核验记录见 [`g722/testdata/README.txt`](g722/testdata/README.txt)），G.722 解码与 FFmpeg 参考逐字节一致，G.726 与 ITU 官方 G.191 参考实现逐字节一致。G.726 的实现与参考对照范围见其来源说明；其他组件保留各自的上游来源及许可。

## 特色

- 🎙️ **摄像头音频兼容转码**：把摄像头常见的 G.711/G.726/G.722/LPCM 音轨转换为适合浏览器播放封装的 AAC/Opus，或转换为 G.711 裸帧
- 🔄 **8 输入 × 4 输出能力矩阵**：`transcode.New` 一个构造器声明全部转换路径，单实例完成解码 → 重采样/声道转换 → 编码
- ⏱️ **PTS 与延时语义完整**：帧级 PTS 推进、时间戳连续性检查（`ErrTimestampDiscontinuity`）、Opus pre-skip 与 AAC priming/尾部 padding 的有效样本标注（`ValidSamplesPerChannel`、`AACTrailer`）
- 🧵 **逐流实例、可并发扩展**：编解码状态、重采样历史与 PTS 计数都在实例内；并发处理多路流时每流独立实例
- 🚫 **零 cgo、零外部进程**：全链路纯 Go，构建与运行都不需要 FFmpeg、libopus 或任何系统编解码库（可选的 Linux purego libopus 编码轨除外，见[已知限制](#已知限制)）
- 🧪 **真实人声验证**：CC0 真实语音样例内置仓库，内置语音参考回归无需 FFmpeg
- 📖 **来源可追溯**：相关包文档与 `testdata/README.txt` 记录算法来源、参考实现、样例许可与核验方式
- 🤝 **联犀生态**：[unitedrhino/things](https://github.com/unitedrhino/things)（联犀 IoT 平台）的音视频接入链路使用同源实现，见[社区与共建](#社区与共建)
- 🎬 **音视频联动**：配套纯 Go 视频编解码与 H.265→H.264 转码库 [unitedrhino/video](https://github.com/unitedrhino/video)（H.264/H.265/HEIC、RK3576 MPP 硬件后端与多架构 SIMD），与本仓库音频能力共同组成联犀纯 Go 实时音视频底座

## 转码格式矩阵

行是输入、列是输出；`✓` 表示 `transcode.New` 可构造该组合，`—` 表示不支持（包括相同编码互转）：

| 输入 \ 输出 | PCMA | PCMU | Opus | AAC-LC |
|---|:---:|:---:|:---:|:---:|
| PCMA | — | ✓ | ✓ | ✓ |
| PCMU | ✓ | — | ✓ | ✓ |
| Opus | ✓ | ✓ | — | ✓ |
| AAC | ✓ | ✓ | ✓ | — |
| PCM | ✓ | ✓ | ✓ | ✓ |
| G.722 | ✓ | ✓ | ✓ | ✓ |
| G.726-32 RTP | ✓ | ✓ | ✓ | ✓ |
| AAC-LATM | ✓ | ✓ | ✓ | ✓ |

矩阵表示当前构造器明确列出的转换路径，不代表任意采样率、声道数或压缩配置都可用。输出只能是 PCMA、PCMU、Opus 或 AAC-LC。

输入边界：

- **PCMA/PCMU**：8 kHz、单声道；输入是裸 RTP payload（不含 RTP 头），每字节一个样本，`Push` 可按任意字节数分块。
- **Opus**：输入是裸 Opus packet，不是 Ogg/WebM；packet 时长须为 2.5 ms 的正整数倍且不超过 120 ms。声道数用 `OpusChannels` 指定（缺省为单声道）。
- **AAC**：输入是单个裸 AAC access unit，不含 ADTS/LATM/容器头；必须在 `Config.ASC` 提供 AudioSpecificConfig。只接受 AAC-LC、单/双声道、每帧每声道 1024 样本；HE-AAC/SBR、PS、PCE/未知声道配置等不在支持范围内。
- **AAC-LATM**：每次 `Push` 输入一个完整 AudioMuxElement；必须提供对应 ASC，流中途改变 AAC 配置会报错。
- **PCM**：输入需提供 `InputSampleRate` 与有效的 `PCMFormat`，payload 必须包含完整交织采样帧。比如 L16 输入可配置 `PCMFormat: pcm.FormatL16(1)`。
- **G.722**：输入按 8 kHz RTP 时钟推进时间戳，解码采样率为 16 kHz；每个 payload 字节对应一个 RTP clock tick。
- **G.726**：仅支持 RFC 3551 的 G726-32 RTP 位序；每个输入字节含两个 8 kHz 样本，不接受 AAL2 位序。

输出默认值：Opus 固定输出 48 kHz、20 ms 帧；AAC 采样率缺省 48 kHz、声道数缺省单声道，采样率必须是 AAC 定义的 13 种之一，每个 AU 为 1024 样本/声道；G.711 输出为 8 kHz 单声道、160 样本（20 ms）一帧。G.711→Opus/AAC 的输入本身固定为 8 kHz 单声道，不受 Opus/AAC 输出声道设置影响。

## 快速开始

### 1. 安装

```bash
go get github.com/unitedrhino/audio/transcode
```

### 2. PCMA → AAC 流式转码

```go
package main

import (
    "bytes"
    "fmt"
    "time"

    "github.com/unitedrhino/audio/transcode"
)

func main() {
    stream, err := transcode.New(transcode.Config{
        Input: transcode.CodecPCMA, Output: transcode.CodecAAC,
        AACSampleRate: 48000, AACChannels: 1, AACBitrate: 64000,
    })
    if err != nil { panic(err) }
    fmt.Printf("ASC: %x\n", stream.AudioSpecificConfig())
    chunk := bytes.Repeat([]byte{0xd5}, 160)
    for i := 0; i < 50; i++ {
        frames, err := stream.Push(chunk, time.Duration(i)*20*time.Millisecond)
        if err != nil { panic(err) }
        for _, f := range frames {
            fmt.Printf("PTS=%v AU=%d bytes\n", f.PTS, len(f.Payload))
        }
    }
    tail, err := stream.Flush()
    if err != nil { panic(err) }
    for _, f := range tail {
        fmt.Printf("PTS=%v AU=%d bytes\n", f.PTS, len(f.Payload))
    }
    if trailer, ok := stream.AACTrailer(); ok {
        fmt.Printf("trailer: %+v\n", trailer)
    }
}
```

要点：`Frame.Payload` 是裸 AAC AU，不是 ADTS 帧；用 `AudioSpecificConfig()` 返回的 ASC 配置 SDP 或容器 sample entry，AU 边界、PTS、priming 与尾部 padding 按目标封装协议单独处理。

### 3. 完整示例程序

```bash
go run ./examples/pcma-to-aac
```

[examples/pcma-to-aac](examples/pcma-to-aac/main.go) 提供零参数演示：生成一秒正弦波并编为 PCMA，逐帧转换为 AAC，`Flush` 后解码验证非静音，打印 ASC、帧数和样本峰值。该示例是合成数据闭环，不替代真实人声验证。

## 流、PTS、延时与错误边界

- 每条媒体流创建并独占一个 `*transcode.Stream`。编解码器状态、重采样历史、缓存和 PTS 计数都在实例内；实例**非并发安全**，同一实例只能由单一调用序列按时间顺序调用 `Push`/`Flush`。并发处理不同流时，每流使用独立实例。
- `Push(payload, pts)` 的 `pts` 是该段输入首个样本的媒体时间。首段建立时间原点；后续段必须连续，时间误差最多容忍一个输入样本周期。可用 `ExpectedInputPTS()` 取得下一段时间；若出现间断，`ErrTimestampDiscontinuity` 成为该实例的 sticky error，应丢弃实例并 `New` 新流。
- AAC 输出每帧 1024 样本/声道；其编码器 priming 为 1024 样本，48 kHz 时约 21.33 ms。Opus 输出的 pre-skip 通过 `Frame.CodecDelaySamples` 给出（本转换器的 48 kHz 编码路径为 312 样本，约 6.5 ms）。`Frame.PTS` 位于包含编码器 priming 的解码时间线上；`ValidSamplesPerChannel`/`ValidSamplesKnown` 标出帧内有效媒体样本。Opus/AAC/LATM 输入的 priming 未知时不会自动裁剪；只有调用方确知输入延时时，才在 `InputCodecDelaySamples` 填入按输入采样率计的每声道样本数，显式指针值 `0` 表示确认无延时，nil 表示未知。AAC 输出完成 `Flush` 后可通过 `AACTrailer()` 读取实际样本数、delay 和 padding。
- 需要重采样时，128-tap sinc 插值最多等待 64 个未来输入样本；PCMA 的 8 kHz 输入对应约 8 ms 的滤波 look-ahead。`Flush` 冲刷这段历史，尾部缺失样本以末样本外推。该 look-ahead 与编码器 priming 是不同概念；总墙钟延迟还受上游 packet 分块和消费端缓存影响，不应简单把 PTS 当作实时输出时延。
- `Flush` 会冲刷重采样器和编码器，并将末尾不完整 AAC 帧补齐；补齐不等于有效音频，需按有效样本和 trailer 处理。重复 `Flush` 返回空结果；`Flush` 后再 `Push` 返回 `ErrClosed`。Push/Flush 转换失败后应废弃该实例，不能靠 `Reset` 清除 sticky error。

## 实现路径与运行依赖

`transcode` 的实际编码/解码链路调用本仓库的 `aac`、`opus` 等 Go 包，不启动 `ffmpeg` 子进程、不使用 cgo，也不依赖系统 FFmpeg 或 libopus。

不要把 `opus.NewEncoder` 和 `opus.NewPuregoEncoder` 混为一谈：前者基于 `go-opus` 的纯 Go 实现；后者是 Linux 专用的 `purego` 动态调用路径，编译虽不需要 cgo，但运行时需要系统 `libopus`（可用 `OPUS_PUREGO_LIB` 指定库路径），库不可用时显式报错且不静默降级。`transcode.New` 不调用 `NewPuregoEncoder`。

集成方的引擎选择与回退策略由调用方自行配置：本库核心转换路径不自动选择外部引擎、不静默切换实现，也不替调用方决定是否回退到其他转码引擎。

## 包结构

| 路径 | 职责 |
|---|---|
| `transcode/` | 组合转码入口：`transcode.New(Config)` 声明输入/输出编码，单实例完成解码 → 重采样/声道转换 → 编码与帧时钟 |
| `aac/` | AAC-LC 裸 access unit 帧级编解码 + AudioSpecificConfig 处理 |
| `opus/` | 纯 Go Opus 编解码统一封装（`go-opus` 移植 + SIMD 运行时自动分派；另有 Linux purego 动态调用 libopus 的可选编码路径） |
| `g711/` | G.711 A 律/μ 律与 16-bit LPCM 流式编解码 |
| `g722/` | G.722 64 kbit/s RTP 负载解码（8 kHz RTP 时钟 / 16 kHz PCM） |
| `g726/` | G.726-32 ADPCM 流式解码，RTP / AAL2 位序显式选择 |
| `latm/` | 受限 MPEG-4 LATM AudioMuxElement 解封装（ASC + 裸 AU） |
| `pcm/` | LPCM 采样格式规范化：L8/L16/L24/S16LE、字节序/符号/声道，输出 s16le 交织 PCM |
| `resample/` | 加窗 sinc 流式重采样（128 tap）+ 单/双声道转换 |
| `examples/pcma-to-aac/` | PCMA → AAC 一键演示（仅依赖公开 API） |
| `*/testdata/` | CC0 真实人声样例与参考数据（测试内置，离线完整运行） |

`transcode` 组合各 codec 与 `resample`，`latm` 还复用 `aac` 的 ASC 校验；各编解码包只做本格式，不感知 RTSP/RTP/SDP 与容器，`transcode` 是唯一组合层。

## 真实案例与验证

解码正确性以真实语料 + 独立参考实现对照，而非仅合成数据：

- **G.722**：CC0 真实人声（Wikimedia Commons，LL-Q1860 (eng)-Grendelkhan-speaking）经 FFmpeg 7.1.5 编码为 64 kbit/s G.722，Go 解码输出与 FFmpeg 独立解码参考**逐字节一致**
- **G.726-32**：算术按 ITU-T G.726 (12/90) 第 4 章独立编写，与官方 ITU-T G.191 STL 参考实现的线性重建**全量 32,768 字节逐字节一致**（官方受限测试序列未随仓库分发）；RTP/AAL2 双位序用 CC0 人声样例验证，SNR ≥ 30 dB
- **AAC-LATM**：CC0 人声经 FFmpeg AAC-LC 编码生成的独立 LOAS/LATM 参考流，解封装 + AAC 解码后能量与参考 PCM 量级一致
- **PCMA → AAC**：确定性信号的定向测试覆盖分块、PTS 推进与 Flush 补齐
- 主要人声回归离线可重复：样例与参考数据内置 `testdata/`。另有可选的独立 FFmpeg 解码、系统 libopus 或外部参考向量测试，具体条件见测试源码。

样例来源、哈希与核验记录见 [`g722/testdata/README.txt`](g722/testdata/README.txt) 与 [`g726/testdata/README.txt`](g726/testdata/README.txt)。

## 质量保证

| 维度 | 门禁 | 现状 |
|---|---|---|
| G.722 解码 | 与 FFmpeg 独立解码参考逐字节比对 | **byte-exact** |
| G.726-32 解码 | ITU-T G.191 官方参考线性重建逐字节对照 + CC0 人声 ≥30 dB SNR | 全量一致 |
| LATM 解封装 | 独立 LOAS 参考流解封装 + AAC 解码能量比对 | 量级一致 |
| PCMA→AAC | 确定性信号定向测试（分块/PTS/Flush） | PASS |
| G.711/PCM 输出 | CC0 人声多输入 → PCMA/PCMU 输出独立参考比对 | PASS |
| Opus | 位精确（bit-exact）测试 + SIMD 分派回归 | PASS |
| 可复现性 | 内置语音样例与参考数据，离线运行 | 可独立运行；可选外部参考测试另行说明 |

## 性能

微基准与链路级资源记录单独成文，见[性能说明](PERFORMANCE.md)。要点与边界：

- 48 kHz Opus 单帧编解码微基准（`CGO_ENABLED=0`、单逻辑 CPU）的数据、环境与三轮结果见 PERFORMANCE.md
- 摄像头链路（G.726/G.722/L16 → AAC，浏览器播放）的历史长窗资源记录同样保留在 PERFORMANCE.md
- **微基准已在独立模块复测，但这些数据不是本独立模块的容量实测**：微基准只覆盖单个编解码函数调用，链路记录来自单仓集成环境的单路观测；不能换算并发路数，4 GB 双路等端到端容量验收方案见 PERFORMANCE.md 的后续压测设计

## 已知限制

- 只做逐帧编解码、重采样与 PTS：不含 RTSP/RTP 打包、SDP 协商、文件容器与播放
- AAC 仅开放 AAC-LC 单/双声道、1024 样本帧；HE-AAC/SBR/PS、960 样本帧、PCE/多声道明确拒绝
- Opus 编码固定 48 kHz CELT-only 路线（go-opus 的 16 kHz 编码质量不达标）；16 kHz SILK/WB 编码另有 Linux 专用 purego 轨，运行时依赖系统 libopus，缺失时报错不降级，且 `transcode.New` 不使用该轨
- G.726 仅 32 kbit/s 档位；`transcode` 链路仅接受 RFC 3551 RTP 位序（底层 `g726` 包支持 AAL2）
- 实例 sticky error 语义：时间戳间断或转换失败后实例必须废弃重建，`Reset` 不清除错误
- AAC 数值表来自 FFmpeg aactab.c 的数据化摘取，其许可义务尚待法务确认（见下节）；AAC/G.726 等编解码器的专利许可与源码许可证是两回事，本项目未做专利检索或法律评估

## 许可与第三方组件说明

本仓库自有代码以 **Apache-2.0** 发布（见 [LICENSE](LICENSE)）。**仓库并非所有代码都源自本项目，也并非完全没有第三方库**；各编解码实现的上游来源与许可如下，再分发前请保留对应声明并自行确认义务：

| 组件 | 上游 | 许可 | 说明 |
|---|---|---|---|
| `opus` | [tphakala/go-opus](https://github.com/tphakala/go-opus)（libopus 位精确 Go 移植）+ [tphakala/simd](https://github.com/tphakala/simd) | go-opus：BSD-3-Clause（含 Xiph.Org 等 libopus 版权声明）；simd：MIT | 编译期依赖，SIMD 内核运行时自动分派 |
| `aac` | [colespringer/waxflow](https://github.com/colespringer/waxflow) | 上游声明 MIT | AAC 编解码逻辑独立实现；**例外**：Huffman 数值表与比例因子频带表来自 FFmpeg n9.0 `aactab.c`（该文件头标 LGPL-2.1-or-later），上游描述为 data-only artifact。表数据的摘取与再分发义务**尚待有权限的法务确认**，来源、提交与哈希记录见 [`aac/doc.go`](aac/doc.go) |
| `g722` | [shenjinti/go722](https://github.com/shenjinti/go722) 派生 | BSD-2-Clause + CMU 不限用途许可 + Steve Underwood 公有领域声明 | 仅保留纯 Go 解码算法，完整许可文本随 [`g722/LICENSE`](g722/LICENSE) 分发 |
| `g711` / `latm` | [bluenviron/mediacommon](https://github.com/bluenviron/mediacommon) | MIT | g711 复用其编解码表；latm 调用其公开解封装 API 并加严格子集检查 |
| `g726` | 按 ITU-T G.726 标准独立实现 | ——（自有实现） | 与官方 G.191 STL 参考逐字节对齐，未复制其源码；参考实现许可是否对本实现产生义务需单独评审 |
| `pcm` / `resample` / `transcode` | 本项目自有实现 | —— | —— |
| 测试样例 | Wikimedia Commons CC0 人声 | CC0 1.0 | 来源与核验见 testdata/README.txt |

AAC 等编解码器的**专利许可/专利地域风险与源码许可证不同**，本项目未做专利检索或法律评估；商用分发前请自行确认。

## 参考

- RFC 3551（RTP 音视频载荷：PCMA/PCMU/G726-32/L8/L16）、RFC 3190（L24）、ITU-T I.366.2 Annex E（AAL2 位序）
- ITU-T G.711 / G.722 / G.726 (12/90)；ITU-T G.191 STL（官方参考实现）
- RFC 6716（Opus）；ISO/IEC 14496-3（AAC / AudioSpecificConfig / LATM）
- 值级对齐参考：FFmpeg 独立解码（仅测试对照，非运行依赖）、ITU-T G.191 G.726 模块

## 参与

PR 欢迎提交，`go test ./...` 必须通过——套件内置 CC0 真实人声与逐字节参考对齐门禁，保证解码始终诚实。

## 社区与共建

欢迎通过任意方式参与共建：

- 提 Issue / PR：本仓库
- ⭐ 欢迎 Star 我们的物联网平台 [unitedrhino/things](https://github.com/unitedrhino/things)——联犀，**AI · 物联网 · SaaS 开发底座**：快速接入设备，用你熟悉的 AI（Skills / CLI）接入与调试设备，结合设备数据与业务工具构建自己的 AI 应用，再扩展为面向客户的 SaaS、行业应用与智能终端；基础版永久免费，支持私有部署。官网：[unitedrhino.com](https://www.unitedrhino.com/zh-CN)
- 🎬 音视频联动：配套视频库 [unitedrhino/video](https://github.com/unitedrhino/video)——纯 Go H.264/H.265 编解码、HEIC 与 H.265→H.264 实时转码
- 扫码关注公众号「云物通科技」，获取版本更新与音视频转码实践分享，一起共建：

<p align="center">
  <img src="assets/wechat-official-account.jpg" alt="微信公众号二维码" width="200"/>
</p>

## 许可

本仓库自有代码 Apache-2.0，详见 [LICENSE](LICENSE)；各子包上游来源与第三方许可见[许可与第三方组件说明](#许可与第三方组件说明)，按其自身许可分发。
