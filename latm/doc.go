// Package latm 将受限的 MPEG-4 LATM AudioMuxElement 解封装为 AAC-LC 的 ASC 与 raw access unit。
//
// 本包只接受带 useSameStreamMux 位的单节目、单层、单子帧 AudioMuxElement；StreamMuxConfig
// 限定 audioMuxVersion=0、allStreamsSameTimeFraming=1、frameLengthType=0，不含 otherData 或
// CRC。AAC 仅开放 AAC-LC、1024 样本帧、单/双声道及 AAC 标准采样率。HE-AAC/SBR/PS、显式采样率
// 或 ASC 扩展、960 样本帧、多节目/层/子帧、其他帧长度类型、LOAS 头和 RTP 头均不由本包解析。
// 收到丢包后调用 Parser.Reset；若后续元素仍使用旧配置，会返回 ErrMissingConfig，直至收到
// 携带新配置的 AudioMuxElement。Parser 按流持有状态且非并发安全。
//
// 实现复用已锁定依赖 github.com/bluenviron/mediacommon/v2 v2.9.6 的
// pkg/codecs/mpeg4audio.AudioMuxElement payload 解码器，并在其前后增加严格的子集检查：上游
// parser 仅接受 audioMuxVersion=0，且 StreamMuxConfig 对部分截断配置有兼容性处理，因此不能
// 单独作为输入校验器。该依赖采用 MIT License（Copyright (c) 2023 aler9）；本包未复制其实现，
// 只调用公开 API。AAC-LC ASC 由 audio/aac 复核。本包不执行 AAC 解码，也不评估 AAC 专利许可。
//
// testdata/reference.wav 是 Wikimedia Commons《Vera de Kok - voice - nl.oga》的 2.5 秒裁剪；
// 原素材来源 https://commons.wikimedia.org/wiki/File:Vera_de_Kok_-_voice_-_nl.oga，SHA-256 为
// 036306aa780abe9abf394ba87b58c51024c89854b845d3f4aadf2e2f9d2ba76a，许可 CC0 1.0
// （https://creativecommons.org/publicdomain/zero/1.0/）。reference.loas 是该 PCM 由 FFmpeg
// 原生 AAC-LC 编码器生成的独立 LOAS/LATM 参考流。自动测试解析 LOAS 帧、调用本包解封装并用
// audio/aac 解码，验证音频能量与参考 PCM 的量级一致。AAC 专利许可不由样本许可或本包实现推定。
package latm
