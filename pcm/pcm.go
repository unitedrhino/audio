// Package pcm 提供线性 PCM（LPCM）到 little-endian 交织 int16（s16le）的
// 纯 Go 流式规范化解码，归入 audio 模块统一音频编解码目录（TASK-166
// 摄像头音频兼容转码共享基础阶段），供 avsvr 等服务在 RTP 解包后按帧调用，
// 不感知 RTSP/RTP/SDP 协议。
//
// # 定位与边界
//
//   - 纯 Go：不使用 cgo，可在 CGO_ENABLED=0 下构建与测试。
//   - 只做采样格式归一化：显式配置受支持的 8/16/24 位采样、字节序、
//     符号形态及单/双声道，输出 s16le 交织 PCM；不做采样率转换（audio/resample）、不做压扩
//     解码（audio/g711），也不做静音检测、丢包隐藏与 RTP 打包；
//     这些归调用方。
//   - 格式由 Format 显式配置，预置 FormatL8/FormatL16/FormatL24 覆盖 RTP
//     标准线性编码：L8 为 8-bit 无符号偏移二进制（偏移 128，RFC 3551
//     §4.5.10，最负信号编码为 0），L16 为 16-bit 二补码网络字节序大端
//     （RFC 3551 §4.5.11），L24 为 24-bit 二补码大端（RFC 3190 §4，
//     编码名 L24）；FormatS16LE 表示显式小端 16-bit 二补码（如 WAV 数据
//     块、本机回环）。位深超过 16 时直接截断低位（无抖动、无增益缩放），
//     与常见 VoIP 栈的右移取高 16 位处理一致。
//   - 声道：支持 1（mono）/2（stereo）交织布局，样本顺序原样保持
//     （RFC 3551 §4.1 低位声道在前），本包不做声道数变换（归
//     audio/resample）。
//
// # 流式语义
//
// Decoder 为逐流有状态对象：不完整的交织采样帧跨 Write 缓存，同一媒体流
// 必须按序送入同一实例，状态不得跨流共享；实例非并发安全，每个 goroutine
// 独立持有。输入可在任意字节位置切帧；未凑齐完整交织帧（每声道一个样本）
// 的尾部在内部缓存并与下次 Write 拼接；Close 时仍有残留则返回 ErrOddBytes
// （结束于不完整样本）或 ErrIncompleteFrame（样本对齐但帧不齐）。错误
// 语义：Write 或下游写出失败后实例进入 sticky 状态，后续调用固定返回该
// 错误；Close 后调用固定返回 ErrClosed。sticky 错误必须废弃实例重建；
// Reset 使帧缓存回到初始状态（如断流重启），但不清除 sticky 错误。
package pcm

import (
	"errors"
	"fmt"
	"io"
)

// ByteOrder 区分多字节线性样本的字节序。单字节样本（8-bit）无字节序概念，
// 本字段被忽略。
type ByteOrder int

const (
	// BigEndian 表示大端字节序（网络字节序），RTP L16/L24 的标准传输形态。
	BigEndian ByteOrder = iota
	// LittleEndian 表示小端字节序，常见于 WAV 数据块等本机形态，需显式配置。
	LittleEndian
)

// String 实现 fmt.Stringer，便于日志输出字节序。
func (b ByteOrder) String() string {
	switch b {
	case BigEndian:
		return "big-endian"
	case LittleEndian:
		return "little-endian"
	default:
		return fmt.Sprintf("pcm: 未知字节序 %d", int(b))
	}
}

// Format 描述输入侧线性 PCM 的采样格式：位宽、字节序、符号形态、偏移与
// 声道数。输出侧固定为 little-endian 交织 int16，不在本结构内配置。
type Format struct {
	// BitDepth 为每个样本的位宽，取 8/16/24。
	BitDepth int
	// ByteOrder 为多字节样本的字节序；BitDepth 为 8 时忽略。
	ByteOrder ByteOrder
	// Signed 表示样本是否为二补码有符号数；false 表示无符号数（如 RTP
	// L8 的偏移二进制），此时用 Offset 表示零点。
	Signed bool
	// Offset 为无符号样本域的零点偏移：样本值减去 Offset 得到带符号幅度
	// （L8 标准偏移为 128，RFC 3551 §4.5.10）。Signed 为 true 时必须为 0。
	Offset int
	// Channels 为交织声道数，取 1（mono）或 2（stereo）。
	Channels int
}

// 预置格式工厂：覆盖 RTP 标准线性编码与显式小端形态，channels 取 1 或 2。

// FormatL8 返回 RTP 标准 L8 线性音频格式：8-bit 无符号偏移二进制（偏移
// 128，RFC 3551 §4.5.10），单字节样本无字节序。
func FormatL8(channels int) Format {
	return Format{BitDepth: 8, Signed: false, Offset: 128, Channels: channels}
}

// FormatL16 返回 RTP 标准 L16 线性音频格式：16-bit 二补码大端（网络字节
// 序，RFC 3551 §4.5.11）。
func FormatL16(channels int) Format {
	return Format{BitDepth: 16, ByteOrder: BigEndian, Signed: true, Channels: channels}
}

// FormatL24 返回 RTP 标准 L24 线性音频格式：24-bit 二补码大端（RFC 3190
// §4，编码名 L24）。
func FormatL24(channels int) Format {
	return Format{BitDepth: 24, ByteOrder: BigEndian, Signed: true, Channels: channels}
}

// FormatS16LE 返回显式小端 16-bit 二补码格式（如 WAV 数据块、本机回环），
// 即本包的输出侧布局，用于字节级直通校验或透传。
func FormatS16LE(channels int) Format {
	return Format{BitDepth: 16, ByteOrder: LittleEndian, Signed: true, Channels: channels}
}

// SampleSize 返回单个样本的字节数（BitDepth/8）。
func (f Format) SampleSize() int { return f.BitDepth / 8 }

// FrameSize 返回一个交织采样帧的字节数（每声道一个样本）。
func (f Format) FrameSize() int { return f.SampleSize() * f.Channels }

// Validate 检查格式的取值组合是否可解码。规则：位宽取 8/16/24；声道数取
// 1/2；字节序必须为合法枚举（8-bit 忽略但仍要求合法）；无符号形态仅支持
// 8-bit 且偏移须落在 0..255（RTP 标准为 128）；有符号形态偏移必须为 0。
func (f Format) Validate() error {
	switch f.BitDepth {
	case 8, 16, 24:
	default:
		return fmt.Errorf("pcm: 非法位宽 %d（取 8/16/24）", f.BitDepth)
	}
	switch f.ByteOrder {
	case BigEndian, LittleEndian:
	default:
		return fmt.Errorf("pcm: 非法字节序 %d", int(f.ByteOrder))
	}
	if f.Channels != 1 && f.Channels != 2 {
		return fmt.Errorf("pcm: 非法声道数 %d（取 1 或 2）", f.Channels)
	}
	if f.Signed {
		if f.Offset != 0 {
			return fmt.Errorf("pcm: 有符号格式偏移必须为 0，got %d", f.Offset)
		}
		return nil
	}
	// 无符号（偏移二进制）形态：本包仅覆盖 RTP 标准的 8-bit L8 用法。
	if f.BitDepth != 8 {
		return fmt.Errorf("pcm: 无符号形态仅支持 8-bit 位宽，got %d", f.BitDepth)
	}
	if f.Offset < 0 || f.Offset > 255 {
		return fmt.Errorf("pcm: 非法偏移 %d（8-bit 取 0..255）", f.Offset)
	}
	return nil
}

// 错误集：调用方可用 errors.Is 判别，具体描述附上下文参数。
var (
	// ErrOddBytes 表示 PCM 字节流结束于不完整的样本（字节数非样本大小整数倍）。
	ErrOddBytes = errors.New("pcm: 字节流结束于不完整的样本")
	// ErrIncompleteFrame 表示 PCM 字节流按样本对齐但结束于不完整的交织声道帧。
	ErrIncompleteFrame = errors.New("pcm: 字节流结束于不完整的交织声道帧")
	// ErrClosed 表示解码器已 Close，不能再写入。
	ErrClosed = errors.New("pcm: 解码器已关闭")
)

// Decoder 是线性 PCM → little-endian 交织 int16 的流式规范化解码器：按
// 构造时的 Format 写入任意字节边界的 PCM 裸流，向构造时的 writer 输出
// s16le 交织 PCM。非并发安全，逐流持有。
type Decoder struct {
	format  Format
	frameSz int       // 一个交织采样帧的字节数
	w       io.Writer // 输出 s16le 的下游
	pending []byte    // 未凑齐一个完整交织帧的字节（0..frameSz-1）
	buf     []byte    // 复用输出字节缓冲
	err     error     // Sticky error：发生错误后固定，实例须废弃重建
	closed  bool
}

// NewDecoder 创建按 format 把线性 PCM 规范化为 little-endian 交织 int16
// 的解码器，输出写入 w。参数：format 须通过 Validate；w 为 nil 时返回错误。
func NewDecoder(format Format, w io.Writer) (*Decoder, error) {
	if err := format.Validate(); err != nil {
		return nil, err
	}
	if w == nil {
		return nil, errors.New("pcm: 输出 writer 为 nil")
	}
	return &Decoder{format: format, frameSz: format.FrameSize(), w: w}, nil
}

// Format 返回解码器的输入格式。
func (d *Decoder) Format() Format { return d.format }

// Write 规范化一段线性 PCM 并把 s16le 交织结果写入构造时的 writer。输入
// 可在任意字节边界切分：不足一个完整交织帧的尾部缓存到下次 Write；返回
// 消耗的输入字节数（恒为 len(p)）。p 为空时为 no-op。sticky error 语义见
// 包文档。
func (d *Decoder) Write(p []byte) (int, error) {
	if d.closed {
		return 0, ErrClosed
	}
	if d.err != nil {
		return 0, d.err
	}
	if len(p) == 0 {
		return 0, nil
	}
	data := p
	if len(d.pending) > 0 {
		data = make([]byte, 0, len(d.pending)+len(p))
		data = append(data, d.pending...)
		data = append(data, p...)
	}
	complete := len(data) / d.frameSz * d.frameSz
	d.pending = append(d.pending[:0], data[complete:]...)
	if complete == 0 {
		return len(p), nil
	}
	if err := d.convert(data[:complete]); err != nil {
		d.err = err
		return len(p), err
	}
	return len(p), nil
}

// convert 把长度为交织帧整数倍的 PCM 转换为 s16le 写入下游。按格式分派：
//
//   - 16-bit LE 有符号：字节级直通（输出布局与输入一致）。
//   - 16-bit BE 有符号：字节对交换。
//   - 24-bit 有符号：三字节按字节序放入 32-bit 容器高 24 位（符号位落在
//     bit31），算术右移 16 位取容器高 16 位（丢弃 24-bit 样本的低 8 位
//     精度，无增益缩放；结果恒在 int16 范围内，转换无回绕）。
//   - 8-bit 无符号：按字节减去配置偏移（L8 为 128）后左移 8 位，对齐
//     16-bit 满幅（0x00→-32768，0xFF→+32512）。
func (d *Decoder) convert(in []byte) error {
	f := d.format
	samples := len(in) / f.SampleSize()
	if cap(d.buf) < samples*2 {
		d.buf = make([]byte, samples*2)
	}
	out := d.buf[:samples*2]
	switch {
	case f.Signed && f.BitDepth == 16 && f.ByteOrder == LittleEndian:
		copy(out, in)
	case f.Signed && f.BitDepth == 16:
		for si, oi := 0, 0; si < len(in); si, oi = si+2, oi+2 {
			out[oi] = in[si+1]
			out[oi+1] = in[si]
		}
	case f.Signed && f.BitDepth == 8:
		for si, oi := 0, 0; si < len(in); si, oi = si+1, oi+2 {
			v16 := int16(int8(in[si])) << 8
			out[oi] = byte(v16)
			out[oi+1] = byte(uint16(v16) >> 8)
		}
	case f.Signed && f.BitDepth == 24 && f.ByteOrder == BigEndian:
		for si, oi := 0, 0; si < len(in); si, oi = si+3, oi+2 {
			v := int32(in[si])<<24 | int32(in[si+1])<<16 | int32(in[si+2])<<8
			v16 := int16(v >> 16)
			out[oi] = byte(v16)
			out[oi+1] = byte(uint16(v16) >> 8)
		}
	case f.Signed && f.BitDepth == 24:
		for si, oi := 0, 0; si < len(in); si, oi = si+3, oi+2 {
			v := int32(in[si+2])<<24 | int32(in[si+1])<<16 | int32(in[si])<<8
			v16 := int16(v >> 16)
			out[oi] = byte(v16)
			out[oi+1] = byte(uint16(v16) >> 8)
		}
	default:
		// 8-bit 无符号偏移二进制（Validate 已限定 BitDepth=8），减偏移后
		// 左移 8 位对齐 s16；自定义偏移的越界值饱和，避免窄整数回绕。
		for si, oi := 0, 0; si < len(in); si, oi = si+1, oi+2 {
			v := (int32(in[si]) - int32(f.Offset)) << 8
			if v > 32767 {
				v = 32767
			} else if v < -32768 {
				v = -32768
			}
			v16 := int16(v)
			out[oi] = byte(v16)
			out[oi+1] = byte(uint16(v16) >> 8)
		}
	}
	if n, err := d.w.Write(out); err != nil {
		return fmt.Errorf("pcm: 写入解码输出失败: %w", err)
	} else if n != len(out) {
		return fmt.Errorf("pcm: 写入解码输出失败: %w", io.ErrShortWrite)
	}
	return nil
}

// Reset 使帧缓存回到初始状态，用于复用同一实例处理同一格式的新流（如断流
// 重启）。sticky error 不清除：出过错的实例必须废弃重建。
func (d *Decoder) Reset() {
	d.pending = d.pending[:0]
	if d.err == nil {
		d.closed = false
	}
}

// Close 关闭解码器。仍有残留字节时按样本对齐与否返回 ErrOddBytes 或
// ErrIncompleteFrame（不吞错，便于调用方感知流损坏）；出错实例 Close 返回
// 其 sticky error。重复 Close 返回 nil。
func (d *Decoder) Close() error {
	if d.closed {
		return nil
	}
	d.closed = true
	if d.err != nil {
		return d.err
	}
	if len(d.pending) > 0 {
		if len(d.pending)%d.format.SampleSize() != 0 {
			d.err = ErrOddBytes
		} else {
			d.err = ErrIncompleteFrame
		}
		return d.err
	}
	return nil
}
