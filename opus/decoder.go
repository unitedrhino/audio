// decoder.go 定义纯 Go Opus 解码器封装。
// 职责：包装 github.com/tphakala/go-opus 的 Decoder，提供与 hraban/opus.v2
// 调用形态一致的 Decode 语义（返回每声道样本数），并显式提供丢包隐藏（PLC）
// 入口供会议混音器等场景在丢帧时续流。
package opus

import (
	"fmt"

	goopus "github.com/unitedrhino/audio/internal/goopus/opus"
)

// Decoder 是有状态的 Opus 解码器：底层 CELT/SILK 解码状态跨 packet 连续，
// 同一码流的 packet 必须按序送入同一个 Decoder；非并发安全，每个 goroutine
// 独立持有。与 hraban/opus.v2 的 Decoder 语义对齐，可直接替换。
type Decoder struct {
	dec        *goopus.Decoder
	sampleRate int
	channels   int
}

// NewDecoder 创建按 sampleRate 采样、channels 声道输出的解码器。
// 参数：sampleRate 取 8000/12000/16000/24000/48000；channels 取 1（mono）或
// 2（stereo）。超出范围返回错误。48kHz 是纯 Go 化全链路的主用规格。
func NewDecoder(sampleRate, channels int) (*Decoder, error) {
	dec, err := goopus.NewDecoder(sampleRate, channels)
	if err != nil {
		return nil, fmt.Errorf("opuscodec: 创建解码器失败(sampleRate=%d channels=%d): %w", sampleRate, channels, err)
	}
	return &Decoder{dec: dec, sampleRate: sampleRate, channels: channels}, nil
}

// SampleRate 返回解码器输出采样率。
func (d *Decoder) SampleRate() int { return d.sampleRate }

// Channels 返回解码器输出声道数。
func (d *Decoder) Channels() int { return d.channels }

// Decode 解码一个 Opus packet 到交织 PCM。
//
// 返回值语义（易错点，W12 实验踩坑）：返回 n 是“每声道样本数”（opus_decode
// 语义），不是交织总数。pcm 须按交织布局容纳 n*Channels 个样本；mono 场景
// n 与交织总数相等，stereo 场景两者相差声道倍数，成功判据必须用 n 而不是
// len(pcm)。例如 48k stereo 20ms 帧成功时 n=960，pcm 应容纳 1920 个样本。
//
// 参数：opusPkt 为裸 Opus packet（不含 Ogg 等容器封装）；pcm 为调用方提供的
// 输出缓冲，容量不足返回错误。解码器不剥离 pre-skip，剥离属于容器层职责。
func (d *Decoder) Decode(opusPkt []byte, pcm []int16) (int, error) {
	n, err := d.dec.Decode(opusPkt, pcm)
	if err != nil {
		return 0, fmt.Errorf("opuscodec: 解码失败(%d bytes): %w", len(opusPkt), err)
	}
	return n, nil
}

// DecodePLC 对一帧丢包执行丢包隐藏（Packet Loss Concealment），按上一帧
// 之后的时长生成补偿性 PCM。会议混音器在上行断流时用它续帧，避免直接静音
// 造成的爆音。
//
// 参数：pcm 的每声道长度决定隐藏时长，必须是 2.5ms 对应样本数的整数倍
// （如 48k 下每声道 120/240/480/960/...）。返回值语义与 Decode 相同：每声道
// 样本数。无前序解码状态时结果不可用，属调用方时序问题，本方法不额外校验。
func (d *Decoder) DecodePLC(pcm []int16) (int, error) {
	// go-opus 约定：nil/空 packet 即触发 PLC，隐藏时长由 len(pcm)/channels 推断。
	n, err := d.dec.Decode(nil, pcm)
	if err != nil {
		return 0, fmt.Errorf("opuscodec: PLC 失败: %w", err)
	}
	return n, nil
}

// Reset 清空跨 packet 的解码器内部状态（overlap-add、能量预测、后置滤波等），
// 用于流重置/切换场景；采样率与声道配置保持不变。mixer 在解码异常重建解码器
// 时可用本方法替代重新构造。
func (d *Decoder) Reset() { d.dec.Reset() }
