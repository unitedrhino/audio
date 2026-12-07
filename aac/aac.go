// 文件说明：封装固定版本 WaxFlow 的 AAC-LC access unit 编解码与 ASC 边界。
package aac

import (
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/colespringer/waxflow/audio"
	"github.com/colespringer/waxflow/codec"
	waxaac "github.com/colespringer/waxflow/codec/aac"
)

// FrameSamples 是 AAC-LC 每个 access unit 的每声道样本数。
const FrameSamples = waxaac.FrameSize

// 错误集用于区分生命周期、输入形状和不支持的 AAC 配置。
var (
	// ErrClosed 表示编码器已完成或解码器已关闭。
	ErrClosed = errors.New("aac: 编解码器已关闭")
	// ErrInvalidPCM 表示交织 PCM 未包含完整的所有声道样本。
	ErrInvalidPCM = errors.New("aac: PCM 长度未按声道数对齐")
	// ErrNilEmit 表示编码器输出回调为空。
	ErrNilEmit = errors.New("aac: 输出回调为空")
	// ErrEmptyAccessUnit 表示解码器收到空 AAC access unit。
	ErrEmptyAccessUnit = errors.New("aac: access unit 为空")
	// ErrUnsupportedProfile 表示 ASC 不属于本包开放的 AAC-LC 配置范围。
	ErrUnsupportedProfile = errors.New("aac: 不支持的 AAC 配置")
)

// EncoderConfig 定义 AAC-LC 编码参数。
type EncoderConfig struct {
	// SampleRate 是 PCM 采样率，须为 AAC 定义的 13 种采样率之一。
	SampleRate int
	// Channels 是声道数，仅支持 1 或 2。
	Channels int
	// Bitrate 是目标总码率，单位为 bit/s；0 使用上游默认值，超出帧约束时由编码器钳制。
	Bitrate int
}

// StreamConfig 是从 AudioSpecificConfig 解析出的 AAC-LC 流参数。
type StreamConfig struct {
	// SampleRate 是每秒样本数。
	SampleRate int
	// Channels 是交织 PCM 声道数。
	Channels int
	// FrameSamples 是每个 AAC access unit 的每声道样本数。
	FrameSamples int
}

// Frame 是编码器产出的一个原始 AAC access unit。
type Frame struct {
	// Data 是不含 ADTS、LATM 或 RTP 头的 AAC raw_data_block；仅在输出回调期间有效。
	Data []byte
	// PTS 是从编码流起点计的样本位置，单位为每声道样本。
	PTS int64
	// Samples 是该 access unit 覆盖的每声道样本数。
	Samples int
}

// Trailer 描述编码结束时的输入长度和 AAC 编码器延迟、补齐长度。
type Trailer struct {
	// Samples 是编码器接收的真实输入样本数，按每声道计。
	Samples int64
	// Delay 是流首需要裁去的编码器预热样本数，按每声道计。
	Delay int64
	// Padding 是流尾需要裁去的补齐样本数，按每声道计。
	Padding int64
}

// Encoder 是逐流 AAC-LC 编码器，按输入顺序维护跨帧 MDCT 与瞬态检测状态；非并发安全。
type Encoder struct {
	enc          *waxaac.Encoder
	format       audio.Format
	config       EncoderConfig
	inputSamples int64
	err          error
	closed       bool
}

// NewEncoder 按 cfg 创建 AAC-LC 编码器；无效采样率、声道数或负码率返回错误。
func NewEncoder(cfg EncoderConfig) (*Encoder, error) {
	if cfg.Channels != 1 && cfg.Channels != 2 {
		return nil, fmt.Errorf("aac: 声道数 %d 不受支持，只能为 1 或 2", cfg.Channels)
	}
	if cfg.Bitrate < 0 {
		return nil, fmt.Errorf("aac: 码率不能为负数: %d", cfg.Bitrate)
	}
	format := audio.Format{
		Rate: cfg.SampleRate, Channels: cfg.Channels,
		Layout: audio.DefaultLayout(cfg.Channels), Type: audio.Float, BitDepth: 32,
	}
	enc, err := waxaac.NewEncoder(format, &waxaac.EncoderOptions{Bitrate: cfg.Bitrate})
	if err != nil {
		return nil, fmt.Errorf("aac: 创建编码器失败: %w", err)
	}
	return &Encoder{enc: enc, format: format, config: cfg}, nil
}

// AudioSpecificConfig 返回编码流的 ASC 副本，可用于容器 sample entry 或 RTP SDP。
func (e *Encoder) AudioSpecificConfig() []byte {
	if e == nil || e.enc == nil {
		return nil
	}
	return append([]byte(nil), e.enc.CodecConfig()...)
}

// SampleRate 返回编码器配置的采样率。
func (e *Encoder) SampleRate() int { return e.config.SampleRate }

// Channels 返回编码器配置的声道数。
func (e *Encoder) Channels() int { return e.config.Channels }

// FrameSize 返回 AAC-LC 每个 access unit 的每声道样本数。
func (e *Encoder) FrameSize() int { return FrameSamples }

// Encode 编码一段交织 int16 PCM，并通过 emit 输出零个或多个原始 AAC access unit。
func (e *Encoder) Encode(pcm []int16, emit func(Frame) error) error {
	if e == nil || e.enc == nil || e.closed {
		return ErrClosed
	}
	if e.err != nil {
		return e.err
	}
	if emit == nil {
		return ErrNilEmit
	}
	if len(pcm)%e.config.Channels != 0 {
		return ErrInvalidPCM
	}
	const maxChunkFrames = FrameSamples
	inputFrames := len(pcm) / e.config.Channels
	for start := 0; start < inputFrames; {
		n := min(maxChunkFrames, inputFrames-start)
		buf := audio.Buffer{
			Fmt: e.format, Stride: n, N: n, Pos: e.inputSamples,
			F: make([]float32, n*e.config.Channels),
		}
		for i := 0; i < n; i++ {
			for ch := 0; ch < e.config.Channels; ch++ {
				buf.F[ch*n+i] = float32(pcm[(start+i)*e.config.Channels+ch]) / 32768
			}
		}
		err := e.enc.Encode(&buf, func(pkt codec.Packet) error {
			frame, err := frameFromPacket(pkt)
			if err != nil {
				return err
			}
			return emit(frame)
		})
		if err != nil {
			e.err = fmt.Errorf("aac: 编码失败: %w", err)
			return e.err
		}
		e.inputSamples += int64(n)
		start += n
	}
	return nil
}

// frameFromPacket 校验上游 AAC packet 的固定帧长并映射为本包逐帧结构。
func frameFromPacket(pkt codec.Packet) (Frame, error) {
	if len(pkt.Data) == 0 {
		return Frame{}, errors.New("AAC 编码器产出了空 access unit")
	}
	if pkt.Dur != FrameSamples {
		return Frame{}, fmt.Errorf("aac: 上游 access unit 帧长异常: got=%d want=%d", pkt.Dur, FrameSamples)
	}
	return Frame{Data: pkt.Data, PTS: pkt.PTS, Samples: int(pkt.Dur)}, nil
}

// Finish 刷出编码器预热和尾部状态；成功或失败后编码器均不能继续使用。
func (e *Encoder) Finish(emit func(Frame) error) (Trailer, error) {
	if e == nil || e.enc == nil || e.closed {
		return Trailer{}, ErrClosed
	}
	if e.err != nil {
		return Trailer{}, e.err
	}
	if emit == nil {
		return Trailer{}, ErrNilEmit
	}
	trailer, err := e.enc.Finish(func(pkt codec.Packet) error {
		frame, err := frameFromPacket(pkt)
		if err != nil {
			return err
		}
		return emit(frame)
	})
	e.closed = true
	if err != nil {
		e.err = fmt.Errorf("aac: 完成编码失败: %w", err)
		return Trailer{}, e.err
	}
	return Trailer{Samples: trailer.Samples, Delay: trailer.Delay, Padding: trailer.Padding}, nil
}

// Decoder 是逐流 AAC-LC 解码器，按输入顺序维护滤波器重叠状态；非并发安全。
type Decoder struct {
	dec    *waxaac.Decoder
	config StreamConfig
	format audio.Format
	err    error
	closed bool
}

// parseASC 使用上游解析 ASC，并把可接受配置限制到本包的 AAC-LC 边界。
func parseASC(asc []byte) (waxaac.Config, StreamConfig, error) {
	cfg, err := waxaac.ParseASC(asc)
	if err != nil {
		return waxaac.Config{}, StreamConfig{}, fmt.Errorf("aac: 解析 ASC 失败: %w", err)
	}
	if cfg.ObjectType != 2 || cfg.SBR || cfg.PS || cfg.FrameLength != FrameSamples {
		return waxaac.Config{}, StreamConfig{}, fmt.Errorf("%w: object_type=%d sbr=%t ps=%t frame_samples=%d",
			ErrUnsupportedProfile, cfg.ObjectType, cfg.SBR, cfg.PS, cfg.FrameLength)
	}
	if cfg.Channels < 1 || cfg.Channels > 2 || cfg.ChannelConfig == 0 {
		return waxaac.Config{}, StreamConfig{}, fmt.Errorf("%w: channel_configuration=%d channels=%d",
			ErrUnsupportedProfile, cfg.ChannelConfig, cfg.Channels)
	}
	stream := StreamConfig{SampleRate: cfg.SampleRate, Channels: cfg.Channels, FrameSamples: cfg.FrameLength}
	return cfg, stream, nil
}

// ParseASC 解析 AudioSpecificConfig，并拒绝 HE-AAC、PS、PCE、多声道和非 1024 帧配置。
func ParseASC(asc []byte) (StreamConfig, error) {
	_, stream, err := parseASC(asc)
	return stream, err
}

// NewDecoder 按 AAC-LC AudioSpecificConfig 创建逐帧解码器。
func NewDecoder(asc []byte) (*Decoder, error) {
	cfg, stream, err := parseASC(asc)
	if err != nil {
		return nil, err
	}
	format, err := cfg.Format()
	if err != nil {
		return nil, fmt.Errorf("aac: 建立 PCM 格式失败: %w", err)
	}
	dec, err := waxaac.NewDecoder(cfg, format)
	if err != nil {
		return nil, fmt.Errorf("aac: 创建解码器失败: %w", err)
	}
	return &Decoder{dec: dec, config: stream, format: format}, nil
}

// Config 返回 ASC 中的采样率、声道数和每声道帧长。
func (d *Decoder) Config() StreamConfig { return d.config }

// SampleRate 返回解码器输出的采样率。
func (d *Decoder) SampleRate() int { return d.config.SampleRate }

// Channels 返回解码器输出的声道数。
func (d *Decoder) Channels() int { return d.config.Channels }

// FrameSize 返回每个 access unit 解码出的每声道样本数。
func (d *Decoder) FrameSize() int { return d.config.FrameSamples }

// Decode 解码一个不含 ADTS 头的 AAC raw_data_block 到交织 int16 PCM；返回每声道样本数。
func (d *Decoder) Decode(accessUnit []byte, pcm []int16) (int, error) {
	if d == nil || d.dec == nil || d.closed {
		return 0, ErrClosed
	}
	if d.err != nil {
		return 0, d.err
	}
	if len(accessUnit) == 0 {
		return 0, ErrEmptyAccessUnit
	}
	want := d.config.FrameSamples * d.config.Channels
	if len(pcm) < want {
		return 0, io.ErrShortBuffer
	}
	written := false
	err := d.dec.Decode(accessUnit, func(buf *audio.Buffer) error {
		if written || buf.Fmt != d.format || buf.N != d.config.FrameSamples {
			return fmt.Errorf("AAC 解码器输出格式不匹配: format=%v frames=%d", buf.Fmt, buf.N)
		}
		for i := 0; i < buf.N; i++ {
			for ch := 0; ch < d.config.Channels; ch++ {
				v := int(math.Round(float64(buf.ChanF(ch)[i]) * 32768))
				v = min(max(v, -32768), 32767)
				pcm[i*d.config.Channels+ch] = int16(v)
			}
		}
		written = true
		return nil
	})
	if err != nil {
		d.err = fmt.Errorf("aac: 解码 access unit 失败(%d bytes): %w", len(accessUnit), err)
		return 0, d.err
	}
	if !written {
		d.err = errors.New("aac: 解码器未输出 PCM 帧")
		return 0, d.err
	}
	return d.config.FrameSamples, nil
}

// Reset 清除跨帧滤波器状态及错误，用于流重置或从新起点解码。
func (d *Decoder) Reset() {
	if d != nil && d.dec != nil && !d.closed {
		d.dec.Reset()
		d.err = nil
	}
}

// Close 释放解码缓冲；重复关闭安全，关闭后不可继续解码。
func (d *Decoder) Close() {
	if d != nil && d.dec != nil && !d.closed {
		d.dec.Release()
		d.closed = true
	}
}
