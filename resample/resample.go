// Package resample 提供纯 Go 的音频重采样与声道转换，归入 audio 模块统一
// 音频编解码目录（TASK-166 摄像头音频兼容转码共享基础阶段）。典型链路：
// G.711/AAC/Opus 解码出的 PCM 经本包对齐到输出采样率与声道布局，再交给
// AAC/Opus 编码或 RTP 打包；不感知 RTSP/RTP/SDP 协议。
//
// # 定位与边界
//
//   - 纯 Go：不使用 cgo，可在 CGO_ENABLED=0 下构建与测试。
//   - 算法为加窗 sinc 插值流式重采样（Hamming 窗，128 tap，截止
//     0.5×min(inRate,outRate)），任意整数/非整数采样率比值统一走同一条
//     数学路径，低通核用于抑制上采样镜像与降采样混叠；逐输出按抽头和
//     归一化保证直流增益恒为 1（任意相位、含 1:1 比值）。语音带宽
//     （300–3400 Hz）下通带起伏 ≤0.6 dB，48k→8k 在 4.6/5/7.9 kHz 输入时
//     的实测混叠幅度比分别为 0.0053/0.0013/0.0002。
//   - 同采样率同声道为字节级直通；同采样率不同声道仅做声道变换（mono↔
//     stereo 精确无量化误差），不经过插值。
//   - PCM 布局固定为 little-endian 交织 int16，与 audio/opus、aisvr
//     audio 包的既有约定一致；float32 变体不提供，需要时再扩。
//   - 只做采样率/声道转换：不做静音检测、时间戳推进与丢包隐藏；这些归
//     调用方。128 tap 对每个输出样本逐抽头计算插值系数和加权值，实际耗时
//     取决于采样率、声道、处理器和并发数，部署时应按目标环境测量；调整
//     tapCount 须同步复核测试约束。
//
// # 流式语义
//
// Resampler 为逐流有状态对象：插值相位与输入历史跨 Write 连续，同一媒体
// 流必须按序送入同一实例，状态不得跨流共享；实例非并发安全，每个
// goroutine 独立持有。输入可在任意字节位置切帧：未凑齐完整的交织 PCM 输入帧
// （每声道 16-bit）会在内部缓存，并与下次 Write 拼接；Close 时仍有残留则
// 返回 ErrIncompleteFrame。输出帧长由采样率比值自然决定，不要求输入帧长
// 恒定。插值最多需要 tapCount/2 个未来输入样本（128 tap 时为 64 个，
// 8kHz 下约 8ms 固有延迟），尾部输出在 Close 冲刷时以末输入样本外推补齐，
// 输出总帧数与 ceil(inFrames×ratio) 偏差不超过 1 帧。采样率/声道在流中途
// 变化不被支持，调用方须重建实例；Reset 使相位与历史缓存回到初始状态
// （如 DTX 断流重启），出过 sticky error 的实例必须废弃，Reset 不清除错误。
package resample

import (
	"errors"
	"fmt"
	"io"
	"math"
)

// 重采样插值内核参数：128 tap Hamming 加窗 sinc，截止 0.5×min(in,out)。
// 理想低通冲激响应 h[d]=2fc·sinc(2fc·d)（sinc(x)=sin(πx)/(πx)，fc 为相对
// 输入网格的数字截止频率），Hamming 窗按 tap 序号固定取值；逐输出按抽头和
// 归一化。测试验证 48k→8k：300–3400 Hz 通带，以及 4.6/5/7.9 kHz 的抗混叠
// 衰减比。调整参数须同步复核测试中的长度、增益与抗混叠约束。
const (
	tapCount = 128
)

// 错误集：调用方可用 errors.Is 判别，具体描述附上下文参数。
var (
	// ErrOddBytes 表示 PCM 字节流结束于不完整的 16-bit 样本。
	ErrOddBytes = errors.New("resample: pcm 字节流结束于不完整的 16-bit 样本")
	// ErrIncompleteFrame 表示 PCM 字节流结束于不完整的交织声道帧。
	ErrIncompleteFrame = errors.New("resample: pcm 字节流结束于不完整的交织声道帧")
	// ErrClosed 表示重采样器已 Close，不能再写入。
	ErrClosed = errors.New("resample: 重采样器已关闭")
)

// Resampler 是有状态的流式重采样器与声道转换器：写入 inRate/inChannels
// 交织 little-endian int16 PCM，向构造时的 writer 输出 outRate/outChannels
// 交织 little-endian int16 PCM。非并发安全，逐流持有。
type Resampler struct {
	inRate      int
	outRate     int
	inChannels  int
	outChannels int
	w           io.Writer

	ratio    float64   // inRate/outRate：每个输出样本在输入网格上的步进
	fc       float64   // 归一化截止频率（相对输入网格，≤0.5）
	hist     []float64 // 输入历史 deque（workCh 交织）
	histBase int64     // hist 首帧对应的输入样本绝对索引
	outIndex int64     // 下一个输出样本序号（相位由 outIndex×ratio 唯一确定）
	pending  []byte    // 未凑齐一个完整交织输入帧的字节（0..2*inChannels-1）
	workCh   int       // 参与重采样的声道数（min(inChannels,outChannels)）
	stereoIn bool      // 输入立体声、输出单声道（先平均再重采样）
	dupOut   bool      // 输入单声道、输出立体声（重采样后交织重复）
	resample bool      // 是否需要插值重采样（同采样率时 false）
	buf      []byte    // 复用输出字节缓冲
	err      error     // Sticky error：发生错误后固定，实例须废弃重建
	closed   bool
}

// New 创建把 inRate/inChannels 转换为 outRate/outChannels 的重采样器，输出
// 写入 w。
//
// 参数：inRate/outRate 为输入/输出采样率（Hz）；inChannels/outChannels 取
// 1（mono）或 2（stereo），交织布局。同采样率同声道返回直通实例（字节原
// 样转发）；同采样率不同声道仅做声道变换。参数非法（采样率 ≤ 0 或超过
// math.MaxInt32、声道数非 1/2、w 为 nil）返回错误。
func New(inRate, outRate, inChannels, outChannels int, w io.Writer) (*Resampler, error) {
	if inRate <= 0 || inRate > math.MaxInt32 {
		return nil, fmt.Errorf("resample: 非法输入采样率 %d", inRate)
	}
	if outRate <= 0 || outRate > math.MaxInt32 {
		return nil, fmt.Errorf("resample: 非法输出采样率 %d", outRate)
	}
	if inChannels != 1 && inChannels != 2 {
		return nil, fmt.Errorf("resample: 非法输入声道数 %d（取 1 或 2）", inChannels)
	}
	if outChannels != 1 && outChannels != 2 {
		return nil, fmt.Errorf("resample: 非法输出声道数 %d（取 1 或 2）", outChannels)
	}
	if w == nil {
		return nil, errors.New("resample: 输出 writer 为 nil")
	}
	r := &Resampler{
		inRate:      inRate,
		outRate:     outRate,
		inChannels:  inChannels,
		outChannels: outChannels,
		w:           w,
		ratio:       float64(inRate) / float64(outRate),
		workCh:      min(inChannels, outChannels),
		stereoIn:    inChannels == 2 && outChannels == 1,
		dupOut:      inChannels == 1 && outChannels == 2,
		resample:    inRate != outRate,
	}
	if !r.resample {
		return r, nil // 直通或纯声道变换：不建插值状态
	}
	// 归一化截止：相对输入网格的 0.5×(out/in)（上采样时 >0.5），
	// 夹到 0.5 提供抗混叠与去镜像。
	fc := 0.5 * float64(outRate) / float64(inRate)
	r.fc = math.Min(fc, 0.5)
	return r, nil
}

// InRate 返回输入采样率。
func (r *Resampler) InRate() int { return r.inRate }

// OutRate 返回输出采样率。
func (r *Resampler) OutRate() int { return r.outRate }

// InChannels 返回输入声道数。
func (r *Resampler) InChannels() int { return r.inChannels }

// OutChannels 返回输出声道数。
func (r *Resampler) OutChannels() int { return r.outChannels }

// Reset 使插值相位与输入历史回到初始状态，用于复用同一实例处理同一参数的
// 新流（如 DTX 断流重启）。sticky error 不清除：出过错的实例必须废弃重建。
func (r *Resampler) Reset() {
	r.hist = r.hist[:0]
	r.histBase = 0
	r.outIndex = 0
	r.pending = r.pending[:0]
	if r.err == nil {
		r.closed = false
	}
}

// Close 冲刷尾部输出并关闭。插值需要一个未来样本，尾部输出在冲刷时以末
// 输入样本外推补齐。正常关闭后重复 Close 返回 nil；出错实例每次 Close
// 均返回其 sticky error，便于调用方感知流损坏。
func (r *Resampler) Close() error {
	if r.closed {
		return r.err
	}
	r.closed = true
	if r.err != nil {
		return r.err
	}
	if r.resample {
		r.emit(true)
	}
	if r.err != nil {
		return r.err
	}
	if len(r.pending) > 0 {
		if len(r.pending)%2 != 0 {
			r.err = ErrOddBytes
		} else {
			r.err = ErrIncompleteFrame
		}
		return r.err
	}
	return nil
}

// Write 转换一段交织 little-endian int16 PCM 并把结果写入构造时的 writer。
//
// 输入可在任意字节边界切分：不足一个完整交织 PCM 帧（每声道 16-bit）的尾部
// 会缓存到下次 Write；返回消耗的输入字节数（恒为 len(pcm)）。Close 时仍有
// 残留则返回 ErrOddBytes 或 ErrIncompleteFrame。下游输出失败后返回已消费字节数
// 与 sticky error，后续调用固定返回该错误，须废弃实例。
func (r *Resampler) Write(pcm []byte) (int, error) {
	if r.closed {
		return 0, ErrClosed
	}
	if r.err != nil {
		return 0, r.err
	}
	if len(pcm) == 0 {
		return 0, nil
	}
	data := pcm
	if len(r.pending) > 0 {
		data = make([]byte, 0, len(r.pending)+len(pcm))
		data = append(data, r.pending...)
		data = append(data, pcm...)
	}
	frameBytes := 2 * r.inChannels
	completeBytes := len(data) / frameBytes * frameBytes
	r.pending = append(r.pending[:0], data[completeBytes:]...)
	if completeBytes == 0 {
		return len(pcm), nil
	}
	data = data[:completeBytes]
	if !r.resample && r.inChannels == r.outChannels {
		// 直通：字节原样转发完整 PCM 帧。
		if n, err := r.w.Write(data); err != nil {
			r.err = fmt.Errorf("resample: 写入输出失败: %w", err)
			return len(pcm), r.err
		} else if n != len(data) {
			r.err = fmt.Errorf("resample: 写入输出失败: %w", io.ErrShortWrite)
			return len(pcm), r.err
		}
		return len(pcm), nil
	}
	frames := len(data) / frameBytes
	in := byteToFloatFrames(data, frames, r.inChannels)
	if !r.resample {
		// 纯声道变换：mono→stereo 交织重复或 stereo→mono 均值，无插值。
		r.writeLE(channelExpand(in, r.dupOut))
		return len(pcm), r.err
	}
	if r.stereoIn {
		// 立体声 → 单声道：先平均降声道，再进单声道重采样引擎。
		work := make([]float64, frames)
		for f := 0; f < frames; f++ {
			work[f] = (in[f*2] + in[f*2+1]) / 2
		}
		in = work
	}
	r.hist = append(r.hist, in...)
	r.emit(false)
	if r.err != nil {
		return len(pcm), r.err
	}
	r.trim()
	return len(pcm), nil
}

// histAt 取输入样本绝对索引 idx 的值；负索引为流的虚拟零填充（首样本之前），
// 越过缓存范围视为缺失（第二返回值 false）。
func (r *Resampler) histAt(idx int64, channel int) (float64, bool) {
	if idx < 0 {
		return 0, true
	}
	if idx < r.histBase || idx >= r.histBase+int64(len(r.hist)/r.workCh) {
		return 0, false
	}
	return r.hist[int(idx-r.histBase)*r.workCh+channel], true
}

// emit 推进插值相位并写出所有可确定的输出样本。flush=true 时允许用末输入
// 样本外推缺失的未来样本（Close 冲刷用）。
//
// 输出 n 位于输入网格 t=ratio×n（ratio=inRate/outRate，每输出步进 1/outRate
// 秒）；插值窗口覆盖输入索引 f-63..f+64（f=floor(t)），正常处理要求窗口
// 右侧 f+64 已到达，未到达即停，剩余输出由 Close 冲刷。逐输出按抽头和
// 归一化，直流增益与相位无关。
func (r *Resampler) emit(flush bool) {
	last := r.histBase + int64(len(r.hist)/r.workCh) - 1 // 最后到达的输入索引
	if last < 0 {
		return // 只有虚拟零填充，无可确定输出
	}
	need := int64(tapCount / 2) // 窗口右侧最远输入索引偏移（f+64）
	var outs []int16
	for {
		t := float64(r.outIndex) * r.ratio // 由整数输出序号计算相位，避免分块累计误差
		f := int64(math.Floor(t))
		if f < 0 {
			f = 0
		}
		if f+need > last && !(flush && f <= last) {
			break // 插值窗口右侧未完整到达（冲刷时仅要求 f 已到达，外推补齐）
		}
		frac := t - float64(f)
		for c := 0; c < r.workCh; c++ {
			outs = append(outs, r.interpSample(f, frac, c))
		}
		r.outIndex++
	}
	if r.dupOut {
		outs = dupToStereo(outs)
	}
	r.writeLE(outs)
}

// interpSample 计算第 f 帧内相位 frac 处、声道 c 的输出样本（int16 已截断）。
func (r *Resampler) interpSample(f int64, frac float64, c int) int16 {
	// tap k 的输入索引为 f-tapCount/2+1+k，共 tapCount 个；d 为 tap 距
	// 输出位置的输入网格距离，理想低通冲激响应 h[d]=2fc·sinc(2fc·d) 加
	// Hamming 窗。逐输出按抽头和归一化，直流增益与相位无关。
	start := f - tapCount/2 + 1
	sum, gain := 0.0, 0.0
	for k := 0; k < tapCount; k++ {
		idx := start + int64(k)
		s, ok := r.histAt(idx, c)
		if !ok {
			s, _ = r.histAt(r.histBase+int64(len(r.hist)/r.workCh)-1, c) // 冲刷外推：以末样本代替缺失的未来样本
		}
		d := float64(idx) - (float64(f) + frac)
		h := 2 * r.fc * sinc(2*r.fc*d) * hammingTap(k)
		sum += h * s
		gain += h
	}
	if gain == 0 {
		return 0
	}
	return clamp16(sum / gain)
}

// writeLE 把输出样本以 little-endian 字节写入下游，失败进入 sticky error。
func (r *Resampler) writeLE(samples []int16) {
	if len(samples) == 0 {
		return
	}
	if cap(r.buf) < len(samples)*2 {
		r.buf = make([]byte, len(samples)*2)
	}
	b := r.buf[:len(samples)*2]
	for i, s := range samples {
		b[i*2] = byte(s)
		b[i*2+1] = byte(uint16(s) >> 8)
	}
	if n, err := r.w.Write(b); err != nil {
		r.err = fmt.Errorf("resample: 写入输出失败: %w", err)
	} else if n != len(b) {
		r.err = fmt.Errorf("resample: 写入输出失败: %w", io.ErrShortWrite)
	}
}

// trim 丢弃历史缓存中不再参与插值的输入帧（最旧仍需索引之前的部分）。
func (r *Resampler) trim() {
	t := float64(r.outIndex) * r.ratio
	f := int64(math.Floor(t))
	need := f - tapCount/2 + 1 // 最旧仍需要的输入索引
	if need <= r.histBase {
		return
	}
	drop := int(need - r.histBase)
	avail := len(r.hist) / r.workCh
	if drop > avail {
		drop = avail
	}
	r.hist = r.hist[drop*r.workCh:]
	r.histBase += int64(drop)
}

// dupToStereo 把单声道 int16 样本重复为交织立体声。
func dupToStereo(in []int16) []int16 {
	out := make([]int16, len(in)*2)
	for i, s := range in {
		out[i*2] = s
		out[i*2+1] = s
	}
	return out
}

// channelExpand 做无重采样的声道变换：dup=true 时逐样本重复为立体声，
// 否则把交织立体声逐帧平均为单声道。输入输出均为 float64 样本。
func channelExpand(in []float64, dup bool) []int16 {
	var out []int16
	if dup {
		out = make([]int16, len(in)*2)
		for i, s := range in {
			v := clamp16(s)
			out[i*2] = v
			out[i*2+1] = v
		}
		return out
	}
	out = make([]int16, len(in)/2)
	for i := range out {
		out[i] = clamp16((in[i*2] + in[i*2+1]) / 2)
	}
	return out
}

// sinc 归一化 sinc：sinc(0)=1，sinc(x)=sin(πx)/(πx)。
func sinc(x float64) float64 {
	if x == 0 {
		return 1
	}
	px := math.Pi * x
	return math.Sin(px) / px
}

// hammingWindow 缓存固定抽头的窗系数，避免每个输出样本重复计算余弦。
var hammingWindow = func() [tapCount]float64 {
	var window [tapCount]float64
	for k := range window {
		n := float64(k) / float64(tapCount-1)
		window[k] = 0.54 - 0.46*math.Cos(2*math.Pi*n)
	}
	return window
}()

// hammingTap 返回固定抽头 k 的 Hamming 窗系数；该系数不随小数相位移动。
func hammingTap(k int) float64 {
	return hammingWindow[k]
}

// clamp16 把浮点样本截断并取整到 int16 范围。
func clamp16(v float64) int16 {
	if v > 32767 {
		return 32767
	}
	if v < -32768 {
		return -32768
	}
	return int16(math.Round(v))
}

// byteToFloatFrames 把交织 little-endian int16 字节流解码为 float64 帧
// （frames×channels 个值，按帧主序）。
func byteToFloatFrames(b []byte, frames, channels int) []float64 {
	out := make([]float64, frames*channels)
	for f := 0; f < frames; f++ {
		for c := 0; c < channels; c++ {
			i := (f*channels + c) * 2
			out[f*channels+c] = float64(int16(uint16(b[i]) | uint16(b[i+1])<<8))
		}
	}
	return out
}
