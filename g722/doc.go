// Package g722 提供纯 Go 的 G.722 64 kbit/s RTP 负载解码器。
//
// RTP G.722 的时钟频率是 8000 Hz，而解码得到的单声道 PCM 采样率是
// 16000 Hz；两者不可混为一谈。输入是去除 RTP 头后的裸 G.722 负载：每个
// 负载字节对应 1 个 8 kHz RTP 时钟 tick，并解出 2 个 16 kHz、signed
// little-endian int16 PCM 样本。160 字节负载因此对应 20 ms、320 个 PCM 样本。
//
// Decoder 是有状态的逐流实例，必须按顺序接收同一流的连续负载；不同流不得
// 共用实例。写入过程中保留子带预测器与合成 QMF 状态。流重连时调用 Reset
// 重置预测器并继续使用同一个 writer，或创建新的 Decoder 指向新 writer。
// writer 输出失败会成为 sticky error，Reset 不会清除；出错实例必须废弃。
// Close 幂等，不关闭调用方传入的 writer。
//
// 解码核心取自 github.com/shenjinti/go722 的固定版本
// v0.0.0-20241018003611-642cc8091058，仅保留其纯 Go G.722 解码算法；
// 上游 Go 包索引标记 BSD-2-Clause，源码许可证另含 CMU 不限用途许可和
// Steve Underwood 对其贡献的公共领域声明。完整许可文本随本目录 LICENSE 分发。本包不使用 cgo，
// 不新增第三方依赖，也不含 LGPL 代码。
package g722
