// Package aac 提供 AAC-LC 原始 access unit 的纯 Go 帧级编解码及 AudioSpecificConfig 处理。
// 编码器接收交织 int16 PCM，按每声道 1024 个样本输出 access unit；解码器以 ASC
// 构造，逐帧还原交织 int16 PCM。ADTS、LATM、MP4、RTP 封装和时间戳调度由调用方负责。
//
// 实现固定依赖 github.com/colespringer/waxflow v0.0.0-20261128210003-689f5a78b526
// （提交 689f5a78b526cf996a783dae16ff93848e9cf969）。上游原始实现采用 MIT License，
// 无 Go 模块依赖；AAC 数值哈夫曼表和比例因子频带表是规范参数数据，来自 FFmpeg
// n9.0 的 aactab.c（提交 d32b387f2b0a484599d4587d651891f0c63c4238，
// SHA-256 dc26f9316026cd807617db09c72424ae2b19b07a1d9c19a45cc05ab9617a32ce）。
// 上游声明这些数值表为 data-only artifact，AAC 编解码逻辑按 ISO/IEC 14496-3
// 独立实现；本包不链接 FFmpeg、不使用 cgo，也不依赖 FFmpeg 运行库。
//
// 本包仅开放 AAC-LC：单声道或双声道、1024 样本帧。HE-AAC/SBR/PS、960 样本帧、
// 多声道及需容器补充声道信息的 channel_configuration=0 明确拒绝。访问单元编码器
// 允许 AAC 定义的 13 种采样率；码率由上游按帧约束钳制。AAC 专利许可不由本包评估。
package aac
