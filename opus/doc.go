// Package opus 提供纯 Go 的 Opus 编解码统一封装，归入 audio 模块统一音频
// 编解码目录（TASK-166 摄像头音频兼容转码共享基础阶段），由原
// share/opuscodec 整体迁移而来；旧 import 路径 share/opuscodec 保留兼容
// 转发（类型别名，见 opuscodec 包文档），调用方按服务逐步迁移到本包。
//
// # 定位与边界
//
//   - 纯 Go：本包及其依赖不使用 cgo，可在 CGO_ENABLED=0 下构建与测试；
//     底层实现为 github.com/tphakala/go-opus 的固定仓内副本 internal/goopus（libopus 的 bit-exact Go 移植，带本项目 MDCT 等热核 SIMD 优化）。
//   - 上游锁定策略：直接依赖上游 tag v1.3.0（对应 commit 94499993126288e971b59dcec02b0a6808b7eafb
//     与 github.com/tphakala/simd v1.14.0），保证可复现构建；以 internal/goopus 随本仓分发
//     需另行授权，当前不做。
//   - 48k 编码 + 全速率解码可用：编码走 48kHz mono/stereo CELT-only 路线，
//     解码支持 8k/12k/16k/24k/48k 全部采样率（W12 实验：go-opus 强制 CELT 下
//     16k 编码质量 NO-GO，已决策全链路只走 48k 编码 + 按需解码，见 W12 编码
//     质量实验报告）。
//   - 16k 编码 purego 轨（W14 前置）：NewPuregoEncoder（encoder_purego.go，
//     仅 linux 构建）经 purego dlopen 系统 libopus 提供 16k SILK/WB 编码，
//     编译免 cgo，运行时依赖系统 libopus（缺失时显式报错不降级）；与 CELT
//     版按采样率分流使用（分流点在 aisvr audio 包 go 轨编码腿）。
//   - 行为对齐：编码器固定 ConstrainedVBR=true（对齐 libopus 默认），包内已
//     规避 go-opus 配置零值与 libopus 默认相反的陷阱；Decode 返回值为每声道
//     样本数（opus_decode 语义），与 hraban/opus.v2 现有调用方一致。
//
// # 与现有 cgo 封装的关系
//
// 本包 API 形态对齐 aisvr audio 包与 imsvr conferenceaudio mixer 对
// hraban/opus.v2 的既有用法（NewDecoder/NewEncoder/Encode/Decode/PLC），
// 便于逐点替换；Repacketizer 提供 RFC 6716 码流级包合并，字节级对齐
// libopus repacketizer。
//
// # 性能与 SIMD
//
// 编解码热核经 tphakala/simd 运行时自动向量化（AVX-512/AVX2/SSE2/NEON
// 自动选档，amd64/arm64 均有汇编内核）：实测 48k 编码较标量路径快约 42%、
// 解码快 5~9%（TASK-151 性能对比第 8 节）。部署环境禁止设置 SIMD_DISABLE
// 环境变量（会强制标量路径显著劣化）；缺省时无需任何配置。
package opus
