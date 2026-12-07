// encoder.go 定义纯 Go Opus 编码器封装。
// 职责：包装 github.com/tphakala/go-opus 的 Encoder，固化 W12 实验验证过的
// 48kHz CELT-only 路线与 libopus 默认码控行为（Constrained VBR），提供帧长
// 校验防止调用方错帧破坏编码器连续状态。
package opus

import (
	"fmt"

	goopus "github.com/unitedrhino/audio/internal/goopus/opus"
)

// EncoderConfig 是编码器构造参数。
type EncoderConfig struct {
	// SampleRate 编码采样率，主用 48000。16kHz 编码经 W12 实验质量 NO-GO，
	// 已决策全链路只走 48k 编码 + 解码侧按需降采样；本字段保留通用取值
	// （8000/12000/16000/24000/48000）仅为兼容 go-opus 能力边界，勿在
	// 生产链路使用 16k 编码。
	SampleRate int

	// Channels 声道数：1 mono 或 2 stereo（pcm 按交织布局）。
	Channels int

	// Bitrate 目标码率 bits/s；0 表示交由编码器按声道数自动选择。
	// W12 实验基线：48k mono 32~64kbps、48k stereo 32~64kbps 与 cgo 无感差异。
	Bitrate int

	// FrameDurationMs 预期帧长（毫秒），取 Opus 合法帧长 5/10/20/40/60；
	// 主用 20（aisvr 按帧转发）、10/60 见于会议混音预算。Encode 按它校验
	// 输入长度，防止错帧送入破坏 CELT 连续状态。2.5ms 本包不收录，需要时再扩。
	FrameDurationMs int

	// Complexity 复杂度 1..10；0 表示库默认（10）。
	Complexity int
}

// Encoder 是有状态的 Opus 编码器：延迟补偿环、DC 阻隔、CELT overlap-add 与
// VBR 水库状态跨帧连续，同一码流的帧必须按序送入同一个 Encoder；非并发安全。
// 编码器固定 OPUS_APPLICATION_AUDIO + FORCE_MODE(CELT_ONLY)，与 W12 实验
// 锁定的纯 Go 路线一致。
type Encoder struct {
	enc     *goopus.Encoder
	cfg     EncoderConfig
	samples int // 每帧每声道样本数，由 SampleRate 与 FrameDurationMs 折算
	preSkip int // 48kHz 归一的 pre-skip 样本数，供容器写 OpusHead
}

// NewEncoder 按 cfg 创建编码器。
//
// 码控行为固定为 Constrained VBR（OPUS_SET_VBR_CONSTRAINT(1)），显式对齐
// libopus 默认。陷阱说明（W12 实验）：go-opus 的 ConstrainedVBR 配置零值为
// false（unconstrained），与 libopus 默认相反，直接透传配置会在不经意间改变
// 码控行为；本包在内部固定传 true 并不对外暴露该开关，调用方无需也无处设置。
func NewEncoder(cfg EncoderConfig) (*Encoder, error) {
	switch cfg.FrameDurationMs {
	case 5, 10, 20, 40, 60:
	default:
		return nil, fmt.Errorf("opuscodec: 非法帧长 %v ms（取 5/10/20/40/60）", cfg.FrameDurationMs)
	}
	// ConstrainedVBR=true：见函数注释的零值陷阱说明。
	enc, err := goopus.NewEncoder(goopus.EncoderConfig{
		SampleRate:     cfg.SampleRate,
		Channels:       cfg.Channels,
		Bitrate:        cfg.Bitrate,
		Complexity:     cfg.Complexity,
		ConstrainedVBR: true,
	})
	if err != nil {
		return nil, fmt.Errorf("opuscodec: 创建编码器失败(sampleRate=%d channels=%d bitrate=%d): %w",
			cfg.SampleRate, cfg.Channels, cfg.Bitrate, err)
	}
	return &Encoder{
		enc:     enc,
		cfg:     cfg,
		samples: cfg.SampleRate * cfg.FrameDurationMs / 1000,
		preSkip: enc.PreSkip(),
	}, nil
}

// SamplesPerFrame 返回每帧每声道样本数（如 48k/20ms = 960），调用方按
// 该值 * Channels 准备交织 PCM。
func (e *Encoder) SamplesPerFrame() int { return e.samples }

// PreSkip 返回编码器 pre-skip，恒为 48kHz 归一值（W12 陷阱：Lookahead 返回
// 编码采样率下样本数，容器 OpusHead 必须写本方法返回值）。
func (e *Encoder) PreSkip() int { return e.preSkip }

// Encode 编码一帧交织 int16 PCM 到 out，返回 packet 字节数（out[:n] 即 packet）。
//
// 参数：pcm 长度必须等于 SamplesPerFrame()*Channels（交织布局），帧长不符
// 返回错误——与 go-opus 直接透传不同，这里强校验以保证喂帧节奏与配置一致；
// out 为调用方提供的输出缓冲，1276 字节可容纳 20ms 单帧 VBR packet，容量
// 为零返回错误。
func (e *Encoder) Encode(pcm []int16, out []byte) (int, error) {
	if want := e.samples * e.cfg.Channels; len(pcm) != want {
		return 0, fmt.Errorf("opuscodec: 帧长不符 got=%d want=%d（%v ms × %d 声道 @%d Hz）",
			len(pcm), want, e.cfg.FrameDurationMs, e.cfg.Channels, e.cfg.SampleRate)
	}
	if len(out) == 0 {
		return 0, fmt.Errorf("opuscodec: 输出缓冲为空")
	}
	n, err := e.enc.Encode(pcm, out)
	if err != nil {
		return 0, fmt.Errorf("opuscodec: 编码失败: %w", err)
	}
	return n, nil
}

// Reset 清空编码器内部状态（延迟补偿环、DC 阻隔、overlap-add、VBR 水库等），
// 用于流切换/重连场景；配置保持不变。
func (e *Encoder) Reset() { e.enc.Reset() }
