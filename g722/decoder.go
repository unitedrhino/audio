// 此文件实现固定 64 kbit/s、16 kHz 单声道输出的 G.722 流式解码器。
// 算法主体基于 github.com/shenjinti/go722@v0.0.0-20241018003611-642cc8091058
// 的纯 Go 解码路径；上游完整许可及来源见同目录 LICENSE 与 doc.go。
package g722

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const (
	// BitRate 是本解码器支持的 G.722 码率，单位为 bit/s。
	BitRate = 64000
	// RTPClockRate 是 RFC 3551 为 G.722 规定的 RTP 时间戳时钟，单位为 Hz。
	RTPClockRate = 8000
	// SampleRate 是解码后单声道 PCM 的采样率，单位为 Hz。
	SampleRate = 16000
	// Channels 是解码输出的声道数。
	Channels = 1
)

var (
	// ErrClosed 表示解码器已关闭；调用 Reset 或新建实例后才能继续解码。
	ErrClosed = errors.New("g722: 解码器已关闭")
	// ErrPayloadTooLarge 表示输入长度无法安全换算为输出 PCM 字节数。
	ErrPayloadTooLarge = errors.New("g722: 输入负载过大")
)

// Decoder 持有一条 G.722 流的自适应子带预测器与 QMF 状态，并将解码的
// 16 kHz 单声道 little-endian int16 PCM 写入构造时提供的 writer。非并发安全。
type Decoder struct {
	state  decoderState
	w      io.Writer
	pcm    []byte
	err    error
	closed bool
}

// NewDecoder 创建一个把 64 kbit/s G.722 裸负载解码为 16 kHz 单声道 PCM 的
// 流式解码器。w 为 nil 时返回错误；解码器不拥有也不会关闭 w。
func NewDecoder(w io.Writer) (*Decoder, error) {
	if w == nil {
		return nil, errors.New("g722: 输出 writer 为 nil")
	}
	d := &Decoder{w: w}
	d.state.reset()
	return d, nil
}

// Write 解码一段不含 RTP 头的 G.722 负载并将 PCM 写入下游。64 kbit/s 模式
// 下每个负载字节产生两个 16 kHz 样本；任意字节数（包括空负载）都可写入。
// 返回已消费的负载字节数。下游失败时状态已推进，错误会固定保留，调用方
// 必须废弃实例；此时仍返回已消费的输入字节数。
func (d *Decoder) Write(payload []byte) (int, error) {
	if d.closed {
		return 0, ErrClosed
	}
	if d.err != nil {
		return 0, d.err
	}
	if len(payload) == 0 {
		return 0, nil
	}
	if len(payload) > int(^uint(0)>>1)/4 {
		return 0, ErrPayloadTooLarge
	}

	outLen := len(payload) * 4
	if cap(d.pcm) < outLen {
		d.pcm = make([]byte, outLen)
	} else {
		d.pcm = d.pcm[:outLen]
	}
	d.state.decode(payload, d.pcm)
	if n, err := d.w.Write(d.pcm); err != nil {
		d.err = fmt.Errorf("g722: 写入解码 PCM 失败: %w", err)
	} else if n != len(d.pcm) {
		d.err = fmt.Errorf("g722: 写入解码 PCM 失败: %w", io.ErrShortWrite)
	}
	if d.err != nil {
		return len(payload), d.err
	}
	return len(payload), nil
}

// Reset 清除自适应预测器和 QMF 历史，以相同参数开始新流；writer 保持不变。
// 已发生下游错误时返回 sticky error，不允许通过 Reset 复活损坏的实例。
func (d *Decoder) Reset() error {
	if d.err != nil {
		return d.err
	}
	d.state.reset()
	d.pcm = d.pcm[:0]
	d.closed = false
	return nil
}

// Close 结束当前流但不关闭下游 writer。无残帧需要冲刷；重复调用返回 nil，
// 首次关闭时若已有 sticky error 则返回该错误。
func (d *Decoder) Close() error {
	if d.closed {
		return nil
	}
	d.closed = true
	return d.err
}

// bandState 保存一个 G.722 子带的预测滤波器、自适应系数与量化步长。
type bandState struct {
	s, sp, sz int
	r         [3]int
	a, ap     [3]int
	p         [3]int
	d         [7]int
	b, bp     [7]int
	sg        [7]int
	nb, det   int
}

// decoderState 保存两路自适应子带与合成 QMF 的逐流历史。
type decoderState struct {
	x    [24]int
	band [2]bandState
}

// reset 把 G.722 预测器与合成滤波状态设为标准初始状态。
func (s *decoderState) reset() {
	*s = decoderState{}
	s.band[0].det = 32
	s.band[1].det = 8
}

// saturate 将中间整数饱和到有符号 16-bit 范围。
func saturate(value int32) int16 {
	sample := int16(value)
	if int32(sample) == value {
		return sample
	}
	if value > 32767 {
		return 32767
	}
	return -32768
}

// block4 更新一个子带的重建信号、零点/极点预测器与自适应系数。
func block4(band *bandState, diff int) {
	var wd1, wd2, wd3 int

	band.d[0] = diff
	band.r[0] = int(saturate(int32(band.s + diff)))
	band.p[0] = int(saturate(int32(band.sz + diff)))

	for i := 0; i < 3; i++ {
		band.sg[i] = band.p[i] >> 15
	}
	wd1 = int(saturate(int32(band.a[1] << 2)))
	if band.sg[0] == band.sg[1] {
		wd2 = -wd1
	} else {
		wd2 = wd1
	}
	if wd2 > 32767 {
		wd2 = 32767
	}
	wd3 = wd2 >> 7
	if band.sg[0] == band.sg[2] {
		wd3 += 128
	} else {
		wd3 -= 128
	}
	wd3 += (band.a[2] * 32512) >> 15
	if wd3 > 12288 {
		wd3 = 12288
	} else if wd3 < -12288 {
		wd3 = -12288
	}
	band.ap[2] = wd3

	band.sg[0] = band.p[0] >> 15
	band.sg[1] = band.p[1] >> 15
	if band.sg[0] == band.sg[1] {
		wd1 = 192
	} else {
		wd1 = -192
	}
	wd2 = (band.a[1] * 32640) >> 15
	band.ap[1] = int(saturate(int32(wd1 + wd2)))
	wd3 = int(saturate(15360 - int32(band.ap[2])))
	if band.ap[1] > wd3 {
		band.ap[1] = wd3
	} else if band.ap[1] < -wd3 {
		band.ap[1] = -wd3
	}

	if diff == 0 {
		wd1 = 0
	} else {
		wd1 = 128
	}
	band.sg[0] = diff >> 15
	for i := 1; i < 7; i++ {
		band.sg[i] = band.d[i] >> 15
		if band.sg[i] == band.sg[0] {
			wd2 = wd1
		} else {
			wd2 = -wd1
		}
		wd3 = (band.b[i] * 32640) >> 15
		band.bp[i] = int(saturate(int32(wd2 + wd3)))
	}

	for i := 6; i > 0; i-- {
		band.d[i] = band.d[i-1]
		band.b[i] = band.bp[i]
	}
	for i := 2; i > 0; i-- {
		band.r[i] = band.r[i-1]
		band.p[i] = band.p[i-1]
		band.a[i] = band.ap[i]
	}

	wd1 = int(saturate(int32(band.r[1] + band.r[1])))
	wd1 = (band.a[1] * wd1) >> 15
	wd2 = int(saturate(int32(band.r[2] + band.r[2])))
	wd2 = (band.a[2] * wd2) >> 15
	band.sp = int(saturate(int32(wd1 + wd2)))

	band.sz = 0
	for i := 6; i > 0; i-- {
		wd1 = int(saturate(int32(band.d[i] + band.d[i])))
		band.sz += (band.b[i] * wd1) >> 15
	}
	band.sz = int(saturate(int32(band.sz)))
	band.s = int(saturate(int32(band.sp + band.sz)))
}

var (
	// G.722 标准量化、尺度自适应和 QMF 合成滤波器系数；解码过程中只读。
	wl   = [...]int{-60, -30, 58, 172, 334, 538, 1198, 3042}
	rl42 = [...]int{0, 7, 6, 5, 4, 3, 2, 1, 7, 6, 5, 4, 3, 2, 1, 0}
	ilb  = [...]int{
		2048, 2093, 2139, 2186, 2233, 2282, 2332, 2383,
		2435, 2489, 2543, 2599, 2656, 2714, 2774, 2834,
		2896, 2960, 3025, 3091, 3158, 3228, 3298, 3371,
		3444, 3520, 3597, 3676, 3756, 3838, 3922, 4008,
	}
	wh  = [...]int{0, -214, 798}
	rh2 = [...]int{2, 1, 2, 1}
	qm2 = [...]int{-7408, -1616, 7408, 1616}
	qm4 = [...]int{
		0, -20456, -12896, -8968, -6288, -4240, -2584, -1200,
		20456, 12896, 8968, 6288, 4240, 2584, 1200, 0,
	}
	qm6 = [...]int{
		-136, -136, -136, -136, -24808, -21904, -19008, -16704,
		-14984, -13512, -12280, -11192, -10232, -9360, -8576, -7856,
		-7192, -6576, -6000, -5456, -4944, -4464, -4008, -3576,
		-3168, -2776, -2400, -2032, -1688, -1360, -1040, -728,
		24808, 21904, 19008, 16704, 14984, 13512, 12280, 11192,
		10232, 9360, 8576, 7856, 7192, 6576, 6000, 5456,
		4944, 4464, 4008, 3576, 3168, 2776, 2400, 2032,
		1688, 1360, 1040, 728, 432, 136, -432, -136,
	}
	qmfCoeffs = [...]int{3, -11, 12, 32, -210, 951, 3876, -805, 362, -156, 53, -11}
)

// decode 通过两个自适应子带逆量化与合成 QMF，将每个 8-bit 码字展开为两个
// signed PCM 样本；输出缓冲区必须恰为输入字节数的 4 倍。
func (s *decoderState) decode(payload, pcm []byte) {
	out := 0
	for _, value := range payload {
		code := int(value)
		lowIndex := code & 0x3f
		highIndex := (code >> 6) & 0x03
		lowIndex >>= 2
		lowDiff := (s.band[0].det * qm6[code&0x3f]) >> 15

		low := s.band[0].s + lowDiff
		if low > 16383 {
			low = 16383
		} else if low < -16384 {
			low = -16384
		}

		lowDiff = (s.band[0].det * qm4[lowIndex]) >> 15
		stepIndex := rl42[lowIndex]
		adapt := (s.band[0].nb * 127) >> 7
		adapt += wl[stepIndex]
		if adapt < 0 {
			adapt = 0
		} else if adapt > 18432 {
			adapt = 18432
		}
		s.band[0].nb = adapt
		scaleIndex := (adapt >> 6) & 31
		scaleShift := 8 - (adapt >> 11)
		if scaleShift < 0 {
			s.band[0].det = ilb[scaleIndex] << -scaleShift
		} else {
			s.band[0].det = ilb[scaleIndex] >> scaleShift
		}
		s.band[0].det <<= 2
		block4(&s.band[0], lowDiff)

		highDiff := (s.band[1].det * qm2[highIndex]) >> 15
		high := s.band[1].s + highDiff
		if high > 16383 {
			high = 16383
		} else if high < -16384 {
			high = -16384
		}

		highIndex = rh2[highIndex]
		adapt = (s.band[1].nb * 127) >> 7
		adapt += wh[highIndex]
		if adapt < 0 {
			adapt = 0
		} else if adapt > 22528 {
			adapt = 22528
		}
		s.band[1].nb = adapt
		scaleIndex = (adapt >> 6) & 31
		scaleShift = 10 - (adapt >> 11)
		if scaleShift < 0 {
			s.band[1].det = ilb[scaleIndex] << -scaleShift
		} else {
			s.band[1].det = ilb[scaleIndex] >> scaleShift
		}
		s.band[1].det <<= 2
		block4(&s.band[1], highDiff)

		copy(s.x[:22], s.x[2:])
		s.x[22] = low + high
		s.x[23] = low - high
		xout1, xout2 := 0, 0
		for i := 0; i < 12; i++ {
			xout2 += s.x[2*i] * qmfCoeffs[i]
			xout1 += s.x[2*i+1] * qmfCoeffs[11-i]
		}
		binary.LittleEndian.PutUint16(pcm[out:], uint16(saturate(int32(xout1>>11))))
		out += 2
		binary.LittleEndian.PutUint16(pcm[out:], uint16(saturate(int32(xout2>>11))))
		out += 2
	}
}
