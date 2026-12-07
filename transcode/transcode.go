// Package transcode 把 G.711、G.726 RTP、LPCM、G.722、AAC-LC LATM 与纯 Go Opus/AAC-LC
// 逐流组合转换，输出可供上层 RTSP/RTP 适配器封包的音频帧；本包不处理 RTP、SDP 或媒体会话。
package transcode

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/unitedrhino/audio/aac"
	"github.com/unitedrhino/audio/g711"
	"github.com/unitedrhino/audio/g722"
	"github.com/unitedrhino/audio/g726"
	"github.com/unitedrhino/audio/latm"
	"github.com/unitedrhino/audio/opus"
	"github.com/unitedrhino/audio/pcm"
	"github.com/unitedrhino/audio/resample"
)

const (
	// G711SampleRate 是 PCMA/PCMU 的固定采样率，单位为 Hz。
	G711SampleRate = 8000
	// OpusSampleRate 是本管线纯 Go Opus 编码器使用的固定采样率，单位为 Hz。
	OpusSampleRate = 48000
	// FrameDuration 是本管线 Opus 输出音频帧采用的帧长。
	FrameDuration = 20 * time.Millisecond

	frameDurationMs     = 20
	g711SamplesPerFrame = G711SampleRate * frameDurationMs / 1000
	opusSamplesPerFrame = OpusSampleRate * frameDurationMs / 1000
	maxOpusSamples      = 5760 // Opus 最大包长 120ms @ 48kHz。

	// AACFrameSamples 是 AAC-LC 每个 access unit 的每声道样本数。
	AACFrameSamples = aac.FrameSamples
	// AACDefaultSampleRate 是 AAC 输出侧未指定采样率时的默认值。
	AACDefaultSampleRate = 48000
)

// Codec 表示本包支持的音频编码或线性采样格式。
type Codec uint8

const (
	// CodecPCMA 表示 G.711 A 律（PCMA）。
	CodecPCMA Codec = iota + 1
	// CodecPCMU 表示 G.711 μ 律（PCMU）。
	CodecPCMU
	// CodecOpus 表示裸 Opus packet，不含 Ogg/WebM 等容器头。
	CodecOpus
	// CodecAAC 表示 AAC-LC access unit，不含 ADTS/LATM/MP4/RTP 封装；输入侧需提供 ASC。
	CodecAAC
	// CodecPCM 表示配置指定采样格式的线性 PCM RTP payload。
	CodecPCM
	// CodecG722 表示 64 kbit/s G.722 RTP payload。
	CodecG722
	// CodecLATM 表示单个 LATM AudioMuxElement RTP payload，需提供 AAC-LC ASC。
	CodecLATM
	// CodecG726 表示 RFC 3551 G726-32/8000 RTP payload，不接收 AAL2 位序。
	CodecG726
)

// String 返回编码名，便于日志与错误上下文使用。
func (c Codec) String() string {
	switch c {
	case CodecPCMA:
		return "PCMA"
	case CodecPCMU:
		return "PCMU"
	case CodecOpus:
		return "Opus"
	case CodecAAC:
		return "AAC"
	case CodecPCM:
		return "PCM"
	case CodecG722:
		return "G722"
	case CodecLATM:
		return "AAC-LATM"
	case CodecG726:
		return "G726-32 RTP"
	default:
		return fmt.Sprintf("未知音频编码(%d)", c)
	}
}

// Config 描述一个方向固定、由单个媒体流独占的转换器。G.711 固定为 8kHz 单声道；
// G.726 RTP 的采样与时钟均为 8kHz，G.722 使用 8kHz RTP 时钟并解码为 16kHz 单声道；Opus 输出固定为 48kHz，声道
// 数可为单声道或立体声；AAC 输出采样率与声道数可配置，压缩输入参数由 ASC 决定。
type Config struct {
	// Input 是输入编码，可为 PCMA、PCMU、Opus、AAC、PCM、G.722、LATM 或 RTP G.726-32。
	Input Codec
	// Output 是输出编码，受支持的输出为与 Input 不同的 PCMA/PCMU/Opus/AAC。
	Output Codec
	// OpusChannels 是 Opus 侧声道数，0 表示单声道，其他合法值为 1 或 2。
	OpusChannels int
	// OpusBitrate 是纯 Go Opus 编码器目标码率，单位为 bit/s；0 使用库默认值。
	OpusBitrate int
	// AACSampleRate 是 AAC 输出侧采样率，单位为 Hz，须为 AAC 定义的 13 种
	// 采样率之一；0 表示 48000。AAC 输入侧采样率由 ASC 决定，本字段不生效。
	AACSampleRate int
	// AACChannels 是 AAC 输出侧声道数，0 表示单声道，其他合法值为 1 或 2。
	AACChannels int
	// AACBitrate 是 AAC 编码器目标总码率，单位为 bit/s；0 使用上游默认值。
	AACBitrate int
	// InputSampleRate 是 PCM 输入的 RTP 采样时钟，单位为 Hz；其他编码忽略。
	InputSampleRate int
	// PCMFormat 描述 PCM 输入的位深、字节序、符号形态和声道数。
	PCMFormat pcm.Format
	// ASC 是 AAC 或 LATM 输入的 AudioSpecificConfig（AAC-LC，单/双声道，1024 样本帧）。
	ASC []byte
	// InputCodecDelaySamples 是调用方明确获知的输入 priming 样本数/声道。
	// Opus 按 48kHz 计，AAC/LATM 按 ASC 采样率计；nil 表示 RTP/SDP 等元数据未提供，
	// 不推定输入由本库生成，也不自动裁剪。指向 0 表示已明确确认无 priming。
	InputCodecDelaySamples *int
}

// Frame 是一个独立拥有 Payload 的输出帧。PTS 是相对于上游媒体时间线的
// time.Duration；SampleRate 与 SamplesPerChannel 定义其输出采样时钟。
type Frame struct {
	// Codec 是 Payload 的编码。
	Codec Codec
	// Payload 是裸编码帧，不含 RTP 或容器封装，调用方可安全保留。
	Payload []byte
	// PTS 是该帧首个样本在输出解码时间线（含编码器 priming/pre-skip 预热
	// 样本）上的呈现时间；解码端应先丢弃 CodecDelaySamples 个 priming 样本
	// 再播放。
	PTS time.Duration
	// SampleRate 是输出编码时钟，Opus 固定为 48000，G.711 固定为 8000，
	// AAC 为输出侧配置采样率。
	SampleRate int
	// SamplesPerChannel 是完整输出包的每声道样本数：Opus 固定 960（20ms），
	// G.711 固定 160（20ms），AAC 固定 1024。
	SamplesPerChannel int
	// ValidSamplesPerChannel 是按已知输入 delay 计算的帧内有效样本数/声道；
	// 未提供输入 delay 时不推定 priming，因此该值包含未能识别的输入预热样本。
	ValidSamplesPerChannel int
	// ValidSamplesKnown 表示有效样本数是否精确；AAC/Opus 输入未提供 delay 时
	// 为 false。
	ValidSamplesKnown bool
	// CodecDelaySamples 是输出编码器的 priming/pre-skip，按输出采样率计：
	// Opus 为 48kHz pre-skip，AAC 为 1024（等于 AAC-LC 帧长），G.711 为 0。
	CodecDelaySamples int
}

// Duration 返回完整编码包占用的媒体时长。
func (f Frame) Duration() time.Duration {
	return samplesDuration(int64(f.SamplesPerChannel), f.SampleRate)
}

// ValidDuration 返回按 ValidSamplesPerChannel 计算的媒体时长；ValidSamplesKnown
// 为 false 时，输入 priming 未知，该时长可能包含未识别的输入预热样本。
func (f Frame) ValidDuration() time.Duration {
	return samplesDuration(int64(f.ValidSamplesPerChannel), f.SampleRate)
}

// 错误集：调用方可用 errors.Is 区分输入、时钟和生命周期错误。
var (
	// ErrUnsupportedConversion 表示请求的输入/输出编码组合不受支持。
	ErrUnsupportedConversion = errors.New("audio/transcode: 不支持的编码转换")
	// ErrInvalidFrame 表示输入帧解码时长无效，或内部 PCM 帧不完整。
	ErrInvalidFrame = errors.New("audio/transcode: 音频帧长度无效")
	// ErrTimestampDiscontinuity 表示输入 PTS 与已接收样本时钟不连续。
	ErrTimestampDiscontinuity = errors.New("audio/transcode: 输入 PTS 不连续")
	// ErrClosed 表示 Flush 后仍继续写入；Reset 可在无 sticky error 时开始新流。
	ErrClosed = errors.New("audio/transcode: 流已冲刷")
)

// Stream 是单条媒体流专用的有状态转换器。编解码器、重采样相位、帧缓存和
// PTS 计数均由实例独占；实例非并发安全，调用方必须按 PTS 顺序调用 Push。
type Stream struct {
	cfg Config

	inputRate       int
	inputSampleRate int
	outputRate      int
	outChannels     int

	stage       bytes.Buffer
	resampler   *resample.Resampler
	g711Decoder *g711.Decoder
	g711Encoder *g711.Encoder
	pcmDecoder  *pcm.Decoder
	g722Decoder *g722.Decoder
	g726Decoder *g726.Decoder // RFC 3551 RTP 位序的单流 G.726-32 状态。
	latmParser  *latm.Parser
	opusEncoder *opus.Encoder
	opusDecoder *opus.Decoder
	aacEncoder  *aac.Encoder
	aacDecoder  *aac.Decoder

	pendingPCM        []int16
	pendingG711       []byte
	decodePCM         []int16
	packet            []byte
	pcmSamples        int64 // 累计重采样 PCM 每声道样本数（含输入 priming，按输出采样率）
	inputPriming      int64 // 调用方明确提供的输入 delay 样本数（按输入采样率）
	inputPrimingKnown bool  // 输入 delay 是否由调用方元数据明确提供
	aacTrailer        *aac.Trailer

	originPTS     time.Duration
	hasOriginPTS  bool
	inputSamples  int64
	outputSamples int64
	err           error
	flushed       bool
}

// New 创建受支持的 G.711、G.726 RTP、PCM、G.722、Opus、AAC 与 LATM 输入转换器。Opus 编码
// 路径使用 audio/opus 的纯 Go 48kHz CELT 编码器，AAC 编解码路径使用
// audio/aac 的纯 Go AAC-LC；不访问系统 libopus 或 libfdk-aac。
func New(cfg Config) (*Stream, error) {
	if cfg.OpusChannels == 0 {
		cfg.OpusChannels = 1
	}
	if cfg.OpusChannels != 1 && cfg.OpusChannels != 2 {
		return nil, fmt.Errorf("audio/transcode: Opus 声道数须为 1 或 2，实际为 %d", cfg.OpusChannels)
	}
	if cfg.OpusBitrate < 0 {
		return nil, fmt.Errorf("audio/transcode: Opus 码率不能为负数: %d", cfg.OpusBitrate)
	}
	if cfg.Output == CodecAAC {
		if cfg.AACSampleRate == 0 {
			cfg.AACSampleRate = AACDefaultSampleRate
		}
		if cfg.AACSampleRate < 0 {
			return nil, fmt.Errorf("audio/transcode: AAC 采样率不能为负数: %d", cfg.AACSampleRate)
		}
		if cfg.AACChannels == 0 {
			cfg.AACChannels = 1
		}
		if cfg.AACChannels != 1 && cfg.AACChannels != 2 {
			return nil, fmt.Errorf("audio/transcode: AAC 声道数须为 1 或 2，实际为 %d", cfg.AACChannels)
		}
		if cfg.AACBitrate < 0 {
			return nil, fmt.Errorf("audio/transcode: AAC 码率不能为负数: %d", cfg.AACBitrate)
		}
	}
	if (cfg.Input == CodecAAC || cfg.Input == CodecLATM) && len(cfg.ASC) == 0 {
		return nil, fmt.Errorf("audio/transcode: AAC/LATM 输入必须提供 AudioSpecificConfig")
	}
	inputPriming := int64(0)
	inputPrimingKnown := cfg.InputCodecDelaySamples != nil
	if cfg.InputCodecDelaySamples != nil {
		if *cfg.InputCodecDelaySamples < 0 {
			return nil, fmt.Errorf("audio/transcode: 输入 codec delay 不能为负数: %d", *cfg.InputCodecDelaySamples)
		}
		if cfg.Input != CodecOpus && cfg.Input != CodecAAC && cfg.Input != CodecLATM {
			return nil, fmt.Errorf("audio/transcode: 仅 Opus/AAC/LATM 输入可配置 codec delay")
		}
		inputPriming = int64(*cfg.InputCodecDelaySamples)
	}

	s := &Stream{
		cfg: cfg, inputRate: G711SampleRate, inputSampleRate: G711SampleRate, outputRate: OpusSampleRate, outChannels: cfg.OpusChannels,
		inputPriming: inputPriming, inputPrimingKnown: inputPrimingKnown,
	}
	switch {
	case (cfg.Input == CodecPCMA || cfg.Input == CodecPCMU) && cfg.Output == CodecOpus:
		if err := s.initG711ToOpus(); err != nil {
			return nil, err
		}
	case cfg.Input == CodecOpus && (cfg.Output == CodecPCMA || cfg.Output == CodecPCMU):
		s.inputRate = OpusSampleRate
		s.inputSampleRate = OpusSampleRate
		s.outputRate = G711SampleRate
		s.outChannels = 1
		if err := s.initOpusToG711(); err != nil {
			return nil, err
		}
	case (cfg.Input == CodecPCMA || cfg.Input == CodecPCMU) && (cfg.Output == CodecPCMA || cfg.Output == CodecPCMU) && cfg.Output != cfg.Input:
		s.inputRate = G711SampleRate
		s.inputSampleRate = G711SampleRate
		s.outputRate = G711SampleRate
		s.outChannels = 1
		if err := s.initG711Passthrough(); err != nil {
			return nil, err
		}
	case (cfg.Input == CodecPCMA || cfg.Input == CodecPCMU) && cfg.Output == CodecAAC:
		s.inputRate = G711SampleRate
		s.outputRate = cfg.AACSampleRate
		s.outChannels = cfg.AACChannels
		if err := s.initG711ToAAC(); err != nil {
			return nil, err
		}
	case cfg.Input == CodecOpus && cfg.Output == CodecAAC:
		s.inputRate = OpusSampleRate
		s.inputSampleRate = OpusSampleRate
		s.outputRate = cfg.AACSampleRate
		s.outChannels = cfg.AACChannels
		if err := s.initOpusToAAC(); err != nil {
			return nil, err
		}
	case cfg.Input == CodecAAC && cfg.Output == CodecOpus:
		if err := s.initAACToOpus(); err != nil {
			return nil, err
		}
	case cfg.Input == CodecPCM && (cfg.Output == CodecAAC || cfg.Output == CodecOpus || cfg.Output == CodecPCMA || cfg.Output == CodecPCMU):
		if err := s.initPCMInput(); err != nil {
			return nil, err
		}
	case cfg.Input == CodecG722 && (cfg.Output == CodecAAC || cfg.Output == CodecOpus || cfg.Output == CodecPCMA || cfg.Output == CodecPCMU):
		if err := s.initG722Input(); err != nil {
			return nil, err
		}
	case cfg.Input == CodecG726 && (cfg.Output == CodecAAC || cfg.Output == CodecOpus || cfg.Output == CodecPCMA || cfg.Output == CodecPCMU):
		if err := s.initG726Input(); err != nil {
			return nil, err
		}
	case cfg.Input == CodecLATM && cfg.Output == CodecAAC:
		if err := s.initLATMToAAC(); err != nil {
			return nil, err
		}
	case cfg.Input == CodecLATM && cfg.Output == CodecOpus:
		if err := s.initLATMToOpus(); err != nil {
			return nil, err
		}
	case cfg.Input == CodecLATM && (cfg.Output == CodecPCMA || cfg.Output == CodecPCMU):
		if err := s.initLATMToG711(); err != nil {
			return nil, err
		}
	case cfg.Input == CodecAAC && (cfg.Output == CodecPCMA || cfg.Output == CodecPCMU):
		if err := s.initAACToG711(); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("%w: %s → %s", ErrUnsupportedConversion, cfg.Input, cfg.Output)
	}
	return s, nil
}

// initG711ToOpus 建立该流独享的 G.711 解码、重采样与纯 Go Opus 编码状态。
func (s *Stream) initG711ToOpus() error {
	law, err := codecLaw(s.cfg.Input)
	if err != nil {
		return err
	}
	s.opusEncoder, err = opus.NewEncoder(opus.EncoderConfig{
		SampleRate:      OpusSampleRate,
		Channels:        s.cfg.OpusChannels,
		Bitrate:         s.cfg.OpusBitrate,
		FrameDurationMs: frameDurationMs,
	})
	if err != nil {
		return fmt.Errorf("audio/transcode: 创建纯 Go Opus 编码器失败: %w", err)
	}
	s.packet = make([]byte, 1276)
	s.resampler, err = resample.New(G711SampleRate, OpusSampleRate, 1, s.cfg.OpusChannels, &s.stage)
	if err != nil {
		return fmt.Errorf("audio/transcode: 创建 G.711→Opus 重采样器失败: %w", err)
	}
	s.g711Decoder, err = g711.NewDecoder(law, s.resampler)
	if err != nil {
		return fmt.Errorf("audio/transcode: 创建 G.711 解码器失败: %w", err)
	}
	return nil
}

// initOpusToG711 建立该流独享的纯 Go Opus 解码、重采样与 G.711 编码状态。
func (s *Stream) initOpusToG711() error {
	law, err := codecLaw(s.cfg.Output)
	if err != nil {
		return err
	}
	s.opusDecoder, err = opus.NewDecoder(OpusSampleRate, s.cfg.OpusChannels)
	if err != nil {
		return fmt.Errorf("audio/transcode: 创建纯 Go Opus 解码器失败: %w", err)
	}
	s.g711Encoder, err = g711.NewEncoder(law, &s.stage)
	if err != nil {
		return fmt.Errorf("audio/transcode: 创建 G.711 编码器失败: %w", err)
	}
	s.resampler, err = resample.New(OpusSampleRate, G711SampleRate, s.cfg.OpusChannels, 1, s.g711Encoder)
	if err != nil {
		return fmt.Errorf("audio/transcode: 创建 Opus→G.711 重采样器失败: %w", err)
	}
	s.decodePCM = make([]int16, maxOpusSamples*s.cfg.OpusChannels)
	return nil
}

// initG711Passthrough 建立 PCMA↔PCMU 同采样率律转换：解码到线性 PCM 后
// 直接用目标律编码。重采样器为 8kHz 单声道→8kHz 单声道，走其同率同声道
// 直通分支（字节原样转发，无插值、无固有延迟）。
func (s *Stream) initG711Passthrough() error {
	inLaw, err := codecLaw(s.cfg.Input)
	if err != nil {
		return err
	}
	outLaw, err := codecLaw(s.cfg.Output)
	if err != nil {
		return err
	}
	if err := s.initG711Output(outLaw); err != nil {
		return err
	}
	s.g711Decoder, err = g711.NewDecoder(inLaw, s.resampler)
	if err != nil {
		return fmt.Errorf("audio/transcode: 创建 G.711 解码器失败: %w", err)
	}
	return nil
}

// initG711Output 建立通用 G.711 输出：重采样到 8kHz 单声道后按指定律编码，
// 供解码类输入复用；输入侧参数须已就绪。
func (s *Stream) initG711Output(law g711.Law) error {
	s.outputRate = G711SampleRate
	s.outChannels = 1
	encoder, err := g711.NewEncoder(law, &s.stage)
	if err != nil {
		return fmt.Errorf("audio/transcode: 创建 G.711 编码器失败: %w", err)
	}
	s.g711Encoder = encoder
	s.resampler, err = resample.New(s.inputSampleRate, G711SampleRate, s.inputChannels(), 1, s.g711Encoder)
	if err != nil {
		return fmt.Errorf("audio/transcode: 创建 %s→G.711 重采样器失败: %w", s.cfg.Input, err)
	}
	return nil
}

// initG711ToAAC 建立该流独享的 G.711 解码、重采样与纯 Go AAC-LC 编码状态。
func (s *Stream) initG711ToAAC() error {
	law, err := codecLaw(s.cfg.Input)
	if err != nil {
		return err
	}
	if err := s.initAACEncoder(); err != nil {
		return err
	}
	s.resampler, err = resample.New(G711SampleRate, s.cfg.AACSampleRate, 1, s.cfg.AACChannels, &s.stage)
	if err != nil {
		return fmt.Errorf("audio/transcode: 创建 G.711→AAC 重采样器失败: %w", err)
	}
	s.g711Decoder, err = g711.NewDecoder(law, s.resampler)
	if err != nil {
		return fmt.Errorf("audio/transcode: 创建 G.711 解码器失败: %w", err)
	}
	return nil
}

// initOpusToAAC 建立该流独享的纯 Go Opus 解码、重采样与纯 Go AAC-LC 编码状态。
func (s *Stream) initOpusToAAC() error {
	if err := s.initAACEncoder(); err != nil {
		return err
	}
	var err error
	decoder, err := opus.NewDecoder(OpusSampleRate, s.cfg.OpusChannels)
	if err != nil {
		return fmt.Errorf("audio/transcode: 创建纯 Go Opus 解码器失败: %w", err)
	}
	s.opusDecoder = decoder
	s.resampler, err = resample.New(OpusSampleRate, s.cfg.AACSampleRate, s.cfg.OpusChannels, s.cfg.AACChannels, &s.stage)
	if err != nil {
		return fmt.Errorf("audio/transcode: 创建 Opus→AAC 重采样器失败: %w", err)
	}
	s.decodePCM = make([]int16, maxOpusSamples*s.cfg.OpusChannels)
	return nil
}

// initAACToOpus 建立 ASC 解析、AAC 解码、重采样与纯 Go Opus 编码状态；
// 输入采样时钟取 ASC 声明的采样率。
func (s *Stream) initAACToOpus() error {
	return s.initAACInput(CodecOpus)
}

// initAACEncoder 按输出侧配置创建 AAC-LC 编码器。
func (s *Stream) initAACEncoder() error {
	encoder, err := aac.NewEncoder(aac.EncoderConfig{
		SampleRate: s.cfg.AACSampleRate,
		Channels:   s.cfg.AACChannels,
		Bitrate:    s.cfg.AACBitrate,
	})
	if err != nil {
		return fmt.Errorf("audio/transcode: 创建 AAC 编码器失败: %w", err)
	}
	s.aacEncoder = encoder
	return nil
}

// Push 输入连续媒体数据并返回已完整生成的输出帧。G.711 可任意字节分块；PCM RTP
// 输入每次须包含完整交织采样帧；G.722 按每个负载字节一个 8 kHz RTP tick 计时；G.726-32
// RTP 每个负载字节包含两个 8 kHz 样本，位序固定为 RFC 3551 而非 AAL2；
// LATM 每次输入一个 AudioMuxElement；Opus 输入是时长为 2.5ms 整数倍且不超过 120ms
// 的裸 packet（可含合规聚合包）；AAC 输入每次恰好一个 access unit。
// pts 是本次输入首个样本的媒体时间；
// 后续 PTS 与采样时钟差异不得超过一个输入样本。
// 返回的帧在后续 Push/Flush 后仍保持有效。转换失败会成为实例 sticky error，
// 调用方应废弃该实例并为其他媒体流创建独立实例。
func (s *Stream) Push(payload []byte, pts time.Duration) ([]Frame, error) {
	if s.err != nil {
		return nil, s.err
	}
	if s.flushed {
		return nil, ErrClosed
	}
	if len(payload) == 0 {
		return nil, nil
	}
	if err := s.checkPTS(pts); err != nil {
		return nil, s.fail(err)
	}

	s.stage.Reset()
	var inputSamples int
	var err error
	switch s.cfg.Input {
	case CodecPCMA, CodecPCMU:
		inputSamples = len(payload)
		_, err = s.g711Decoder.Write(payload)
	case CodecPCM:
		frameSize := s.cfg.PCMFormat.FrameSize()
		if frameSize <= 0 || len(payload)%frameSize != 0 {
			err = fmt.Errorf("%w: PCM RTP payload 字节数 %d 不是交织帧大小 %d 的整数倍", ErrInvalidFrame, len(payload), frameSize)
		} else {
			inputSamples = len(payload) / frameSize
			_, err = s.pcmDecoder.Write(payload)
		}
	case CodecG722:
		inputSamples = len(payload)
		_, err = s.g722Decoder.Write(payload)
	case CodecG726:
		inputSamples = len(payload) * 2
		_, err = s.g726Decoder.Write(payload)
	case CodecOpus:
		var decodedPerChannel int
		decodedPerChannel, err = s.opusDecoder.Decode(payload, s.decodePCM)
		if err == nil && (decodedPerChannel <= 0 || decodedPerChannel > maxOpusSamples || decodedPerChannel%(OpusSampleRate/400) != 0) {
			err = fmt.Errorf("%w: Opus packet 解码为 %d 样本/声道，要求 120 样本的正整数倍且不超过 %d（120ms）", ErrInvalidFrame, decodedPerChannel, maxOpusSamples)
		}
		if err == nil {
			inputSamples = decodedPerChannel
			pcm := s.decodePCM[:decodedPerChannel*s.cfg.OpusChannels]
			err = s.writePCM(pcm)
		}
	case CodecAAC, CodecLATM:
		accessUnit := payload
		if s.cfg.Input == CodecLATM {
			unit, parseErr := s.latmParser.ParseAudioMuxElement(payload)
			if parseErr != nil {
				err = parseErr
			} else if !bytes.Equal(unit.ASC, s.cfg.ASC) {
				err = fmt.Errorf("%w: LATM 流内配置变更不受支持", ErrUnsupportedConversion)
			} else {
				accessUnit = unit.Data
			}
		}
		var decodedPerChannel int
		if err == nil {
			decodedPerChannel, err = s.aacDecoder.Decode(accessUnit, s.decodePCM)
		}
		if err == nil && decodedPerChannel != AACFrameSamples {
			err = fmt.Errorf("%w: AAC access unit 为 %d 样本/声道，要求 %d", ErrInvalidFrame, decodedPerChannel, AACFrameSamples)
		}
		if err == nil {
			inputSamples = decodedPerChannel
			pcm := s.decodePCM[:decodedPerChannel*s.aacDecoder.Channels()]
			err = s.writePCM(pcm)
		}
	}
	if err != nil {
		return nil, s.fail(fmt.Errorf("audio/transcode: %s 输入处理失败: %w", s.cfg.Input, err))
	}
	s.inputSamples += int64(inputSamples)
	frames, err := s.collectStage(false)
	if err != nil {
		return frames, s.fail(err)
	}
	return frames, nil
}

// checkPTS 建立首个输入 PTS，并检查后续数据是否紧邻已接收样本时钟。
func (s *Stream) checkPTS(pts time.Duration) error {
	if !s.hasOriginPTS {
		s.originPTS = pts
		s.hasOriginPTS = true
		return nil
	}
	want := s.originPTS + samplesDuration(s.inputSamples, s.inputRate)
	tolerance := uint64(time.Second / time.Duration(s.inputRate))
	if durationDistance(pts, want) > tolerance {
		return fmt.Errorf("%w: got=%s want=%s tolerance=%s", ErrTimestampDiscontinuity, pts, want, time.Second/time.Duration(s.inputRate))
	}
	return nil
}

// writePCM 把交织 little-endian int16 PCM 送入当前流的重采样器。
func (s *Stream) writePCM(pcm []int16) error {
	channels := s.inputChannels()
	if len(pcm)%channels != 0 {
		return fmt.Errorf("%w: PCM 样本数 %d 不能被声道数 %d 整除", ErrInvalidFrame, len(pcm), channels)
	}
	b := make([]byte, len(pcm)*2)
	for i, sample := range pcm {
		binary.LittleEndian.PutUint16(b[i*2:], uint16(sample))
	}
	_, err := s.resampler.Write(b)
	return err
}

// inputChannels 返回当前输入侧交织 PCM 声道数。G.711 输入固定单声道，
// 不受 OpusChannels 影响。
func (s *Stream) inputChannels() int {
	switch s.cfg.Input {
	case CodecPCMA, CodecPCMU:
		return 1
	case CodecAAC, CodecLATM:
		return s.aacDecoder.Channels()
	case CodecPCM:
		return s.cfg.PCMFormat.Channels
	case CodecG722:
		return g722.Channels
	case CodecG726:
		return g726.Channels
	default:
		return s.cfg.OpusChannels
	}
}

// collectStage 消费重采样器刚写入 stage 的 PCM 字节或 G.711 payload。
func (s *Stream) collectStage(flush bool) ([]Frame, error) {
	switch s.cfg.Output {
	case CodecOpus:
		return s.collectOpusPCM(s.stage.Bytes(), flush)
	case CodecAAC:
		return s.collectAACPCM(s.stage.Bytes(), flush)
	default:
		return s.collectG711(s.stage.Bytes(), flush)
	}
}

// collectOpusPCM 累积 PCM 并只把完整的 20ms 帧送入编码器；Flush 时补齐
// 尾帧并追加冲刷帧，使总包时长覆盖有效样本加编码器 pre-skip。
func (s *Stream) collectOpusPCM(pcm []byte, flush bool) ([]Frame, error) {
	frameBytes := 2 * s.cfg.OpusChannels
	if len(pcm)%frameBytes != 0 {
		return nil, fmt.Errorf("%w: 重采样器输出 %d 字节，不是完整交织 PCM 样本", ErrInvalidFrame, len(pcm))
	}
	for i := 0; i < len(pcm); i += 2 {
		s.pendingPCM = append(s.pendingPCM, int16(binary.LittleEndian.Uint16(pcm[i:])))
	}
	s.pcmSamples += int64(len(pcm) / frameBytes)
	var frames []Frame
	frameValues := opusSamplesPerFrame * s.cfg.OpusChannels
	for len(s.pendingPCM) >= frameValues {
		frame, err := s.encodeOpusFrame(s.pendingPCM[:frameValues])
		if err != nil {
			return frames, err
		}
		frames = append(frames, frame)
		s.pendingPCM = s.pendingPCM[frameValues:]
	}
	if flush && s.pcmSamples > 0 {
		if len(s.pendingPCM) > 0 {
			padded := make([]int16, frameValues)
			copy(padded, s.pendingPCM)
			frame, err := s.encodeOpusFrame(padded)
			if err != nil {
				return frames, err
			}
			frames = append(frames, frame)
			s.pendingPCM = s.pendingPCM[:0]
		}
		// pre-skip 冲刷：解码端先丢弃 pre-skip 个 priming 样本才能对齐
		// 有效音频，因此总包时长必须覆盖有效样本加 pre-skip；不足时补
		// 静音冲刷帧，否则解码端尾部真实音频会缺失。冲刷帧的
		// ValidSamplesPerChannel 为 0，容器按 end-trim 裁剪。
		for s.outputSamples < int64(s.outputCodecDelay())+s.pcmSamples {
			frame, err := s.encodeOpusFrame(make([]int16, frameValues))
			if err != nil {
				return frames, err
			}
			frames = append(frames, frame)
		}
	}
	return frames, nil
}

// encodeOpusFrame 编码一帧纯 Go Opus 并按累计有效样本标注帧内有效长度。
func (s *Stream) encodeOpusFrame(pcm []int16) (Frame, error) {
	valid := s.validSamplesAt(s.outputSamples, opusSamplesPerFrame)
	n, err := s.opusEncoder.Encode(pcm, s.packet)
	if err != nil {
		return Frame{}, fmt.Errorf("audio/transcode: 纯 Go Opus 编码失败: %w", err)
	}
	frame := Frame{
		Codec:                  CodecOpus,
		Payload:                append([]byte(nil), s.packet[:n]...),
		PTS:                    s.outputPTS(),
		SampleRate:             OpusSampleRate,
		SamplesPerChannel:      opusSamplesPerFrame,
		ValidSamplesPerChannel: int(valid),
		ValidSamplesKnown:      s.inputEffectiveSamplesKnown(),
		CodecDelaySamples:      s.opusEncoder.PreSkip(),
	}
	s.outputSamples += opusSamplesPerFrame
	return frame, nil
}

// collectAACPCM 累积重采样 PCM 并按 1024 样本 access unit 喂 AAC 编码器；
// Flush 时把余量交给编码器补齐，冲刷其尾部并记录 Trailer 元信息。
func (s *Stream) collectAACPCM(pcm []byte, flush bool) ([]Frame, error) {
	frameBytes := 2 * s.cfg.AACChannels
	if len(pcm)%frameBytes != 0 {
		return nil, fmt.Errorf("%w: 重采样器输出 %d 字节，不是完整交织 PCM 样本", ErrInvalidFrame, len(pcm))
	}
	for i := 0; i < len(pcm); i += 2 {
		s.pendingPCM = append(s.pendingPCM, int16(binary.LittleEndian.Uint16(pcm[i:])))
	}
	s.pcmSamples += int64(len(pcm) / frameBytes)
	var frames []Frame
	emit := func(unit aac.Frame) error {
		frames = append(frames, s.makeAACFrame(unit))
		return nil
	}
	frameValues := AACFrameSamples * s.cfg.AACChannels
	for len(s.pendingPCM) >= frameValues {
		if err := s.aacEncoder.Encode(s.pendingPCM[:frameValues], emit); err != nil {
			return frames, err
		}
		s.pendingPCM = s.pendingPCM[frameValues:]
	}
	if flush && s.pcmSamples > 0 {
		if len(s.pendingPCM) > 0 {
			if err := s.aacEncoder.Encode(s.pendingPCM, emit); err != nil {
				return frames, err
			}
			s.pendingPCM = s.pendingPCM[:0]
		}
		trailer, err := s.aacEncoder.Finish(emit)
		if err != nil {
			return frames, fmt.Errorf("audio/transcode: 冲刷 AAC 编码器失败: %w", err)
		}
		s.aacTrailer = &trailer
	}
	return frames, nil
}

// makeAACFrame 把 AAC access unit 包装为输出帧：PTS 沿解码输出时间线推进，
// 有效样本按 [priming, priming+有效输入) 与本 AU 区间的重叠计算，因此首个
// AU（纯 priming 预热）有效长度为 0。
func (s *Stream) makeAACFrame(unit aac.Frame) Frame {
	valid := s.validSamplesAt(s.outputSamples, AACFrameSamples)
	frame := Frame{
		Codec:                  CodecAAC,
		Payload:                append([]byte(nil), unit.Data...),
		PTS:                    s.outputPTS(),
		SampleRate:             s.outputRate,
		SamplesPerChannel:      AACFrameSamples,
		ValidSamplesPerChannel: int(valid),
		ValidSamplesKnown:      s.inputEffectiveSamplesKnown(),
		CodecDelaySamples:      AACFrameSamples,
	}
	s.outputSamples += AACFrameSamples
	return frame
}

// collectG711 缓存重采样得到的 G.711 样本，并按每帧 160 样本输出。
func (s *Stream) collectG711(payload []byte, flush bool) ([]Frame, error) {
	s.pendingG711 = append(s.pendingG711, payload...)
	s.pcmSamples += int64(len(payload))
	var frames []Frame
	for len(s.pendingG711) >= g711SamplesPerFrame {
		frame := s.makeG711Frame(s.pendingG711[:g711SamplesPerFrame])
		frames = append(frames, frame)
		s.pendingG711 = s.pendingG711[g711SamplesPerFrame:]
	}
	if flush && len(s.pendingG711) > 0 {
		valid := len(s.pendingG711)
		silencePCM := make([]byte, (g711SamplesPerFrame-valid)*2)
		s.stage.Reset()
		if _, err := s.g711Encoder.Write(silencePCM); err != nil {
			return frames, fmt.Errorf("audio/transcode: 编码 G.711 尾部静音失败: %w", err)
		}
		s.pendingG711 = append(s.pendingG711, s.stage.Bytes()...)
		if len(s.pendingG711) != g711SamplesPerFrame {
			return frames, fmt.Errorf("%w: G.711 Flush 尾帧为 %d 字节，要求 %d", ErrInvalidFrame, len(s.pendingG711), g711SamplesPerFrame)
		}
		frames = append(frames, s.makeG711Frame(s.pendingG711))
		s.pendingG711 = s.pendingG711[:0]
	}
	return frames, nil
}

// makeG711Frame 复制一帧 G.711 payload 并按 8kHz 时钟推进 PTS。
func (s *Stream) makeG711Frame(payload []byte) Frame {
	valid := s.validSamplesAt(s.outputSamples, g711SamplesPerFrame)
	frame := Frame{
		Codec:                  s.cfg.Output,
		Payload:                append([]byte(nil), payload...),
		PTS:                    s.outputPTS(),
		SampleRate:             G711SampleRate,
		SamplesPerChannel:      g711SamplesPerFrame,
		ValidSamplesPerChannel: valid,
		ValidSamplesKnown:      s.inputEffectiveSamplesKnown(),
	}
	s.outputSamples += g711SamplesPerFrame
	return frame
}

// outputPTS 将输出编码包的首样本序号映射回媒体时间线，并扣除输出编码器 priming；
// 若调用方声明输入 delay，首个有效样本会在流起点之后再偏移该 delay。
func (s *Stream) outputPTS() time.Duration {
	if !s.hasOriginPTS {
		return 0
	}
	return s.originPTS + samplesDuration(s.outputSamples-int64(s.outputCodecDelay()), s.outputRate)
}

// outputCodecDelay 返回输出编码器 priming 样本数，按输出采样率计。
func (s *Stream) outputCodecDelay() int {
	switch s.cfg.Output {
	case CodecOpus:
		if s.opusEncoder != nil {
			return s.opusEncoder.PreSkip()
		}
	case CodecAAC:
		return AACFrameSamples
	}
	return 0
}

// inputPrimingOutputSamples 把调用方明确提供的输入 delay 按输入/输出采样率映射到
// 重采样器输出时钟，四舍五入到最近的输出样本；未提供时不推定输入 priming。
func (s *Stream) inputPrimingOutputSamples() int64 {
	if !s.inputPrimingKnown || s.inputPriming == 0 || s.inputRate <= 0 || s.outputRate <= 0 {
		return 0
	}
	numerator := s.inputPriming*int64(s.outputRate) + int64(s.inputRate)/2
	return numerator / int64(s.inputRate)
}

// inputEffectiveSamplesKnown 返回输入有效样本数是否可精确确认；AAC/LATM/Opus 输入需显式提供 delay 元数据。
func (s *Stream) inputEffectiveSamplesKnown() bool {
	switch s.cfg.Input {
	case CodecPCMA, CodecPCMU, CodecPCM, CodecG722, CodecG726:
		return true
	case CodecOpus, CodecAAC, CodecLATM:
		return s.inputPrimingKnown
	default:
		return false
	}
}

// validSamplesAt 返回输出样本区间与有效媒体区间的交集长度。输出码流的前
// outputCodecDelay 个样本是编码器 priming；仅调用方明确提供时才裁剪输入 priming。
func (s *Stream) validSamplesAt(start, length int64) int {
	validStart := int64(s.outputCodecDelay()) + s.inputPrimingOutputSamples()
	validEnd := int64(s.outputCodecDelay()) + s.pcmSamples
	frameEnd := start + length
	left := max(start, validStart)
	right := min(frameEnd, validEnd)
	if right <= left {
		return 0
	}
	return int(right - left)
}

// AudioSpecificConfig 返回 AAC 输出流的 ASC 副本，可用于 RTP SDP 或容器
// sample entry；非 AAC 输出返回 nil。
func (s *Stream) AudioSpecificConfig() []byte {
	if s.aacEncoder == nil {
		return nil
	}
	return s.aacEncoder.AudioSpecificConfig()
}

// AACTrailer 返回 Flush 后 AAC 编码器的尾部元信息：Samples 为编码器收到的
// 真实输入样本数，Delay 为流首需裁去的 priming 样本数，Padding 为流尾需
// 裁去的补齐样本数（均按每声道、输出采样率计）。仅 AAC 输出且 Flush 完成
// 后有值，其他情况返回 false。
func (s *Stream) AACTrailer() (aac.Trailer, bool) {
	if s.aacTrailer == nil {
		return aac.Trailer{}, false
	}
	return *s.aacTrailer, true
}

// Flush 冲刷重采样器延迟与编码器尾部状态并结束当前流。Opus 输出会在尾部
// 追加冲刷包，使总包时长覆盖有效样本加 pre-skip（解码端裁剪后恰好保留全部
// 有效音频）；AAC 输出交由编码器 Finish 补齐 priming 与补齐样本。末尾不足
// 一个输出帧的有效音频以静音补齐为完整包，ValidSamplesPerChannel 保留补齐
// 前长度，纯冲刷帧为 0；没有有效尾样本时不额外生成包。重复调用返回空结果；
// 之后 Push 返回 ErrClosed。
func (s *Stream) Flush() ([]Frame, error) {
	if s.err != nil {
		return nil, s.err
	}
	if s.flushed {
		return nil, nil
	}
	s.stage.Reset()
	if s.pcmDecoder != nil {
		if err := s.pcmDecoder.Close(); err != nil {
			return nil, s.fail(fmt.Errorf("audio/transcode: 冲刷 PCM 解码器失败: %w", err))
		}
	}
	if s.g722Decoder != nil {
		if err := s.g722Decoder.Close(); err != nil {
			return nil, s.fail(fmt.Errorf("audio/transcode: 冲刷 G.722 解码器失败: %w", err))
		}
	}
	if s.g726Decoder != nil {
		if err := s.g726Decoder.Close(); err != nil {
			return nil, s.fail(fmt.Errorf("audio/transcode: 冲刷 G.726 解码器失败: %w", err))
		}
	}
	if err := s.resampler.Close(); err != nil {
		return nil, s.fail(fmt.Errorf("audio/transcode: 冲刷重采样器失败: %w", err))
	}
	frames, err := s.collectStage(true)
	if err != nil {
		return frames, s.fail(err)
	}
	s.flushed = true
	return frames, nil
}

// Reset 清空当前流的重采样、编解码、帧缓存与时钟状态，以相同配置开始一条
// 新流。sticky error 不可清除；发生错误后必须创建新的 Stream。
func (s *Stream) Reset() error {
	if s.err != nil {
		return s.err
	}
	s.resampler.Reset()
	if s.pcmDecoder != nil {
		s.pcmDecoder.Reset()
	}
	if s.g722Decoder != nil {
		if err := s.g722Decoder.Reset(); err != nil {
			return err
		}
	}
	if s.g726Decoder != nil {
		decoder, err := g726.NewDecoder(g726.PackingRTP, s.resampler)
		if err != nil {
			return fmt.Errorf("audio/transcode: 重建 G.726 解码器失败: %w", err)
		}
		s.g726Decoder = decoder
	}
	if s.opusEncoder != nil {
		s.opusEncoder.Reset()
	}
	if s.opusDecoder != nil {
		s.opusDecoder.Reset()
	}
	if s.aacDecoder != nil {
		s.aacDecoder.Reset()
	}
	if s.cfg.Input == CodecLATM {
		if err := s.initLATMParser(); err != nil {
			return err
		}
	}
	if s.aacEncoder != nil {
		// AAC 编码器无原地 Reset，重建等价实例。
		if err := s.initAACEncoder(); err != nil {
			return err
		}
		s.aacTrailer = nil
	}
	s.stage.Reset()
	s.pendingPCM = s.pendingPCM[:0]
	s.pendingG711 = s.pendingG711[:0]
	s.pcmSamples = 0
	s.originPTS = 0
	s.hasOriginPTS = false
	s.inputSamples = 0
	s.outputSamples = 0
	s.flushed = false
	return nil
}

// ExpectedInputPTS 返回按已接收输入样本推算的下一段预期 PTS；尚未收到数据时
// 返回 false。该值可供上游按采样时钟生成连续时间戳。
func (s *Stream) ExpectedInputPTS() (time.Duration, bool) {
	if !s.hasOriginPTS {
		return 0, false
	}
	return s.originPTS + samplesDuration(s.inputSamples, s.inputRate), true
}

// fail 记录首次流级错误，确保后续操作始终返回同一错误。
func (s *Stream) fail(err error) error {
	if s.err == nil {
		s.err = err
	}
	return s.err
}

// codecLaw 将外部 PCMA/PCMU 编码映射为 G.711 子包压扩律。
func codecLaw(codec Codec) (g711.Law, error) {
	switch codec {
	case CodecPCMA:
		return g711.Alaw, nil
	case CodecPCMU:
		return g711.Mulaw, nil
	default:
		return 0, fmt.Errorf("%w: %s 不是 G.711 编码", ErrUnsupportedConversion, codec)
	}
}

// samplesDuration 用整数商余计算采样时长，避免长流乘法溢出。
func samplesDuration(samples int64, rate int) time.Duration {
	rate64 := int64(rate)
	seconds := samples / rate64
	remainder := samples % rate64
	return time.Duration(seconds)*time.Second + time.Duration(remainder)*time.Second/time.Duration(rate)
}

// durationDistance 返回两个时间点的无符号差值，避免 time.Duration 减法溢出。
func durationDistance(a, b time.Duration) uint64 {
	if a >= b {
		return uint64(a) - uint64(b)
	}
	return uint64(b) - uint64(a)
}
