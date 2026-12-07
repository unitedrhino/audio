// Package g711 提供纯 Go 的 G.711（A 律/μ 律）与 16-bit LPCM 的流式编解码，
// 归入 audio 模块统一音频编解码目录（TASK-166 摄像头音频兼容转码共享基础
// 阶段），供 avsvr 等服务在 RTP 解包后按帧调用，不感知 RTSP/RTP/SDP 协议。
//
// # 定位与边界
//
//   - 纯 Go：不使用 cgo，可在 CGO_ENABLED=0 下构建与测试。
//   - 编解码表直接复用 github.com/bluenviron/mediacommon/v2 v2.9.6 的
//     pkg/codecs/g711（MIT License，Copyright (c) 2023 aler9），已随
//     share/go.mod 引入、无新增依赖；该库按 14-bit 内部位宽、big-endian
//     字节序表示解码结果，本包换算为 16-bit 有符号 little-endian 交织 PCM。
//   - G.711 标准采样率固定 8000 Hz；每字节恰为一个样本，payload 任意长度
//     均合法（与 RTP 打包边界无关）。本包逐样本处理，声道交织布局由
//     payload 自身决定，与声道数无关（RTP PCMA/PCMU 通常为单声道）。
//   - 只做编解码：不做丢包隐藏、静音检测、时间戳推进与 RTP 打包；这些归
//     调用方。
//
// # 流式语义
//
// Decoder/Encoder 为逐流对象：G.711 逐样本无记忆、无跨帧状态，但实例绑定
// 压扩律与下游 writer，实例非并发安全，每个 goroutine 独立持有。Decoder
// 接受任意长度 payload（含奇数字节）；Encoder 按 16-bit 样本对齐消费 PCM，
// 奇数字节输入视为流损坏（sticky error）。错误语义：Write 或下游写出失败
// 后实例进入 sticky 状态，后续调用固定返回该错误；Close 后调用固定返回
// ErrClosed。两类错误都必须废弃实例重建，Reset 语义不适用。
package g711

import (
	"errors"
	"fmt"
	"io"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/g711"
)

// Law 区分 G.711 的两种压扩律。
type Law int

const (
	// Alaw 表示 A 律（PCMA，欧洲/中国常见）。
	Alaw Law = iota
	// Mulaw 表示 μ 律（PCMU，北美/日本常见）。
	Mulaw
)

// String 实现 fmt.Stringer，便于日志输出律型。
func (l Law) String() string {
	switch l {
	case Alaw:
		return "alaw"
	case Mulaw:
		return "mulaw"
	default:
		return fmt.Sprintf("g711: 未知律型 %d", int(l))
	}
}

// 错误集：调用方可用 errors.Is 判别，具体描述附上下文参数。
var (
	// ErrOddBytes 表示编码器收到的 PCM 字节流长度为奇数，无法按 16-bit
	// 样本对齐（仅编码器 PCM 输入会出现；G.711 payload 任意长度均合法）。
	ErrOddBytes = errors.New("g711: pcm 字节长度为奇数，无法按 16-bit 对齐")
	// ErrClosed 表示编解码器已 Close，不能再使用。
	ErrClosed = errors.New("g711: 编解码器已关闭")
)

// Decoder 是 A 律/μ 律 → LPCM16 的流式解码器：按任意字节边界写入 G.711 裸
// payload，向构造时的 writer 输出 little-endian 交织 int16 PCM（每输入字节
// 展开为一个样本）。非并发安全，逐流持有。
type Decoder struct {
	law    Law
	swap   []byte // big-endian → little-endian 交换复用缓冲
	err    error  // Sticky error：发生错误后固定，实例须废弃重建
	w      io.Writer
	closed bool
}

// NewDecoder 创建按 law 解码为 little-endian 交织 LPCM 的解码器，输出写入
// w。参数：law 取 Alaw 或 Mulaw；w 为 nil 或 law 非法时返回错误。
func NewDecoder(law Law, w io.Writer) (*Decoder, error) {
	if law != Alaw && law != Mulaw {
		return nil, fmt.Errorf("g711: 非法律型 %d", int(law))
	}
	if w == nil {
		return nil, errors.New("g711: 输出 writer 为 nil")
	}
	return &Decoder{law: law, w: w}, nil
}

// Law 返回解码器的压扩律。
func (d *Decoder) Law() Law { return d.law }

// Write 解码一段 G.711 裸 payload 并把 little-endian int16 PCM 写入构造时
// 的 writer。任意长度均合法（每字节一个样本）；p 为空时为 no-op。
// 返回写入的 G.711 字节数（恒为 len(p)，满足 io.Writer 契约）。sticky
// error 语义见包文档。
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
	if err := d.decode(p); err != nil {
		d.err = err
		return len(p), err
	}
	return len(p), nil
}

// decode 把 G.711 字节流解码为 little-endian PCM 写入下游。mediacommon
// Unmarshal 恒分配新切片（14-bit 域 big-endian 字节），本方法原地交换为
// little-endian 后写出。
func (d *Decoder) decode(buf []byte) error {
	var be []byte
	switch d.law {
	case Alaw:
		var out g711.Alaw
		out.Unmarshal(buf)
		be = out
	case Mulaw:
		var out g711.Mulaw
		out.Unmarshal(buf)
		be = out
	}
	if cap(d.swap) < len(be) {
		d.swap = make([]byte, len(be))
	}
	le := d.swap[:len(be)]
	for i := 0; i+1 < len(be); i += 2 {
		le[i] = be[i+1]
		le[i+1] = be[i]
	}
	if n, err := d.w.Write(le); err != nil {
		return fmt.Errorf("g711: 写入解码输出失败: %w", err)
	} else if n != len(le) {
		return fmt.Errorf("g711: 写入解码输出失败: %w", io.ErrShortWrite)
	}
	return nil
}

// Close 关闭解码器。G.711 payload 任意长度合法，无残帧概念；重复 Close
// 返回 nil。
func (d *Decoder) Close() error {
	d.closed = true
	return nil
}

// Encoder 是 LPCM16 → A 律/μ 律的流式编码器：按样本边界写入 little-endian
// 交织 int16 PCM，向构造时的 writer 输出 G.711 裸 payload（每样本一个
// 字节）。奇数字节输入视为流损坏（sticky error）。非并发安全，逐流持有。
type Encoder struct {
	law    Law
	swap   []byte // little-endian → big-endian 交换复用缓冲
	err    error  // Sticky error：发生错误后固定，实例须废弃重建
	w      io.Writer
	closed bool
}

// NewEncoder 创建把 little-endian 交织 LPCM 按 law 编码的编码器，输出写入
// w。参数：law 取 Alaw 或 Mulaw；w 为 nil 或 law 非法时返回错误。
func NewEncoder(law Law, w io.Writer) (*Encoder, error) {
	if law != Alaw && law != Mulaw {
		return nil, fmt.Errorf("g711: 非法律型 %d", int(law))
	}
	if w == nil {
		return nil, errors.New("g711: 输出 writer 为 nil")
	}
	return &Encoder{law: law, w: w}, nil
}

// Law 返回编码器的压扩律。
func (e *Encoder) Law() Law { return e.law }

// Write 编码一段 little-endian 交织 int16 PCM 并把 G.711 payload 写入构造
// 时的 writer。按完整样本（2 字节）消费；p 为空时为 no-op。返回消耗的
// PCM 字节数（恒为 len(p)）。sticky error 语义见包文档。
func (e *Encoder) Write(pcm []byte) (int, error) {
	if e.closed {
		return 0, ErrClosed
	}
	if e.err != nil {
		return 0, e.err
	}
	if len(pcm) == 0 {
		return 0, nil
	}
	if len(pcm)%2 != 0 {
		e.err = ErrOddBytes
		return 0, e.err
	}
	if cap(e.swap) < len(pcm) {
		e.swap = make([]byte, len(pcm))
	}
	be := e.swap[:len(pcm)]
	// mediacommon Marshal 按大端取样：little-endian → big-endian 字节交换。
	for i := 0; i+1 < len(pcm); i += 2 {
		be[i] = pcm[i+1]
		be[i+1] = pcm[i]
	}
	var out []byte
	switch e.law {
	case Alaw:
		out, e.err = g711.Alaw(be).Marshal()
	case Mulaw:
		out, e.err = g711.Mulaw(be).Marshal()
	}
	if e.err != nil {
		return 0, fmt.Errorf("g711: 编码失败: %w", e.err)
	}
	if n, err := e.w.Write(out); err != nil {
		e.err = fmt.Errorf("g711: 写入编码输出失败: %w", err)
		return len(pcm), e.err
	} else if n != len(out) {
		e.err = fmt.Errorf("g711: 写入编码输出失败: %w", io.ErrShortWrite)
		return len(pcm), e.err
	}
	return len(pcm), nil
}

// Close 关闭编码器。PCM 输入按样本对齐（奇数字节已在 Write 拒绝），无
// 残帧概念，本方法仅做关闭语义；重复 Close 返回 nil。
func (e *Encoder) Close() error {
	e.closed = true
	return nil
}
