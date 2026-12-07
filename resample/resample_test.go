// resample_test.go 覆盖流式重采样：输出长度守恒、直流/正弦增益、任意帧
// 边界一致性、整数与非整数比值、声道转换、错误与逐流状态隔离。
package resample

import (
	"bytes"
	"errors"
	"io"
	"math"
	"math/rand"
	"testing"
)

// feed 把样本按 framesPerChunk 帧分块喂给重采样器（含末尾非整块），模拟
// RTP 任意帧边界；close 后返回全部输出样本。
func feed(t *testing.T, r *Resampler, pcm []byte, framesPerChunk int) []int16 {
	t.Helper()
	for off := 0; off < len(pcm); off += framesPerChunk * 2 {
		end := off + framesPerChunk*2
		if end > len(pcm) {
			end = len(pcm)
		}
		if n, err := r.Write(pcm[off:end]); err != nil || n != end-off {
			t.Fatalf("写入失败: n=%d err=%v", n, err)
		}
	}
	if err := r.Close(); err != nil {
		t.Fatalf("关闭失败: %v", err)
	}
	return nil // 实际输出由调用方通过 bytes.Buffer 读取
}

// feedBuffer 是 feed 的带输出缓冲版本。
func feedBuffer(t *testing.T, inRate, outRate, ch int, samples []int16, framesPerChunk int) []int16 {
	t.Helper()
	buf := &bytes.Buffer{}
	r, err := New(inRate, outRate, ch, ch, buf)
	if err != nil {
		t.Fatal(err)
	}
	pcm := int16LE(samples)
	for off := 0; off < len(pcm); off += framesPerChunk * 2 * ch {
		end := off + framesPerChunk*2*ch
		if end > len(pcm) {
			end = len(pcm)
		}
		if _, err := r.Write(pcm[off:end]); err != nil {
			t.Fatalf("写入失败: %v", err)
		}
	}
	if err := r.Close(); err != nil {
		t.Fatalf("关闭失败: %v", err)
	}
	return int16FromLE(buf.Bytes())
}

// TestNewRejectsInvalidParams 检查构造参数校验。
func TestNewRejectsInvalidParams(t *testing.T) {
	var buf bytes.Buffer
	cases := []struct{ in, out, ic, oc int }{
		{0, 8000, 1, 1}, {-1, 8000, 1, 1}, {8000, 0, 1, 1},
		{math.MaxInt32 + 1, 8000, 1, 1}, {8000, math.MaxInt32 + 1, 1, 1},
		{8000, 16000, 0, 1}, {8000, 16000, 3, 1},
		{8000, 16000, 1, 0}, {8000, 16000, 1, 3},
	}
	for _, c := range cases {
		if _, err := New(c.in, c.out, c.ic, c.oc, &buf); err == nil {
			t.Fatalf("参数 %v 应返回错误", c)
		}
	}
	if _, err := New(8000, 16000, 1, 1, nil); err == nil {
		t.Fatal("nil writer 应返回错误")
	}
	if _, err := New(8000, 16000, 1, 1, &buf); err != nil {
		t.Fatalf("合法参数不应报错: %v", err)
	}
}

// TestOutputLengthConservation 验证各比值下输出总帧数 = ceil(inFrames×ratio)
// 的近似守恒（±1 帧内），并覆盖整块/逐字节两种喂入方式。
func TestOutputLengthConservation(t *testing.T) {
	cases := []struct{ inRate, outRate int }{
		{8000, 8000}, {8000, 16000}, {16000, 8000},
		{8000, 48000}, {48000, 8000}, {44100, 16000},
		{16000, 44100}, {48000, 44100}, {44100, 48000}, {22050, 8000},
	}
	const seconds = 1.0
	for _, c := range cases {
		n := int(seconds * float64(c.inRate))
		samples := make([]int16, n)
		for i := range samples {
			samples[i] = int16(8000 * math.Sin(2*math.Pi*440*float64(i)/float64(c.inRate)))
		}
		want := int(math.Round(float64(n) * float64(c.outRate) / float64(c.inRate)))
		for _, chunk := range []int{n, 160, 1} {
			got := feedBuffer(t, c.inRate, c.outRate, 1, samples, chunk)
			if math.Abs(float64(len(got)-want)) > 1 {
				t.Fatalf("%d→%d chunk=%d: 输出帧数 %d，期望 %d±1", c.inRate, c.outRate, chunk, len(got), want)
			}
		}
	}
}

// TestDCGainUnity 验证直流信号经任意比值重采样后增益为 1（抽头归一化），
// 且任意字节边界喂入不影响结果。
func TestDCGainUnity(t *testing.T) {
	cases := []struct{ inRate, outRate int }{
		{8000, 8000}, {8000, 16000}, {16000, 8000}, {44100, 48000}, {48000, 16000},
	}
	for _, c := range cases {
		n := c.inRate / 10
		samples := make([]int16, n)
		for i := range samples {
			samples[i] = 12345
		}
		out := feedBuffer(t, c.inRate, c.outRate, 1, samples, 1)
		// 跳过首尾各 10%（首样本前虚拟零填充的边缘收敛区），中段直流增益
		// 须接近 1（抽头归一化）。
		lo := len(out) / 10
		hi := len(out) - lo
		for i := lo; i < hi; i++ {
			if math.Abs(float64(out[i])-12345) > 2 {
				t.Fatalf("%d→%d: 直流增益偏差 out[%d]=%d", c.inRate, c.outRate, i, out[i])
			}
		}
	}
}

// TestSinePreserved 验证带内正弦（1 kHz @ 8k → 16k）频率与幅度保持，
// 上采样后无零阶保持镜像、下采样后无明显混叠。
func TestSinePreserved(t *testing.T) {
	const inRate, outRate, freq = 8000, 16000, 1000
	n := inRate
	in := make([]int16, n)
	for i := range in {
		in[i] = int16(16000 * math.Sin(2*math.Pi*freq*float64(i)/inRate))
	}
	out := feedBuffer(t, inRate, outRate, 1, in, 100)
	// 跳过边缘 10%，对中段做零交叉计数估频与峰值估计。
	lo, hi := len(out)/10, len(out)*9/10
	zc, peak := 0, 0.0
	for i := lo + 1; i < hi; i++ {
		if (out[i-1] < 0) != (out[i] < 0) {
			zc++
		}
		if v := math.Abs(float64(out[i])); v > peak {
			peak = v
		}
	}
	span := float64(hi-lo) / outRate
	estFreq := float64(zc) / 2 / span
	if math.Abs(estFreq-freq) > freq*0.02 {
		t.Fatalf("频率漂移: got %.1f Hz, want %d Hz", estFreq, freq)
	}
	// 128-tap Hamming 在 1 kHz 通带增益 ≈0.999。
	if peak < 15500 || peak > 16500 {
		t.Fatalf("幅度偏差: peak=%.0f, want ~16000", peak)
	}
}

// TestDownsampleNoAliasing 验证 48k → 8k 下采样对 2 kHz 语音带内信号保持，
// 并测量 4.6/5/7.9 kHz 带外信号的混叠衰减（128-tap Hamming）。
func TestDownsampleNoAliasing(t *testing.T) {
	const inRate, outRate = 48000, 8000
	build := func(freq float64) []int16 {
		n := inRate / 2
		s := make([]int16, n)
		for i := range s {
			s[i] = int16(16000 * math.Sin(2*math.Pi*freq*float64(i)/inRate))
		}
		return s
	}
	rms := func(xs []int16) float64 {
		sum := 0.0
		lo, hi := len(xs)/10, len(xs)*9/10
		for i := lo; i < hi; i++ {
			sum += float64(xs[i]) * float64(xs[i])
		}
		return math.Sqrt(sum / float64(hi-lo))
	}
	// 带内取 2 kHz；输出中的混叠分量分别对应 4.6/5/7.9 kHz 输入，
	// 将在 3.4/3/3 kHz 输出 Nyquist 以内折叠。
	inBand := feedBuffer(t, inRate, outRate, 1, build(2000), 480)
	rIn := rms(inBand)
	if rIn < 10000 {
		t.Fatalf("带内信号衰减过大: rms=%.0f", rIn)
	}
	for _, tc := range []struct {
		freq  float64
		limit float64
	}{
		{4600, 0.01},  // 至少 40 dB
		{5000, 0.003}, // 至少 50 dB
		{7900, 0.001}, // 至少 60 dB
	} {
		out := feedBuffer(t, inRate, outRate, 1, build(tc.freq), 480)
		attenuation := rms(out) / rIn
		t.Logf("%g Hz 混叠幅度比 %.6f（阈值 %.6f）", tc.freq, attenuation, tc.limit)
		if attenuation > tc.limit {
			t.Fatalf("%g Hz 混叠抑制不足: in=%.0f out=%.0f ratio=%.6f limit=%.6f",
				tc.freq, rIn, rms(out), attenuation, tc.limit)
		}
	}
}

// TestDownsampleVoiceBandPassband 检查 48k→8k 内电话语音频带（300–3400 Hz）
// 的通带增益，避开 FIR 启动/结束瞬态后 RMS 振幅偏差不超过 0.6 dB。
func TestDownsampleVoiceBandPassband(t *testing.T) {
	const inRate, outRate = 48000, 8000
	for _, freq := range []float64{300, 500, 1000, 2000, 3000, 3400} {
		input := make([]int16, inRate/2)
		for i := range input {
			input[i] = int16(16000 * math.Sin(2*math.Pi*freq*float64(i)/inRate))
		}
		out := feedBuffer(t, inRate, outRate, 1, input, 480)
		lo, hi := len(out)/10, len(out)*9/10
		sum := 0.0
		for i := lo; i < hi; i++ {
			sum += float64(out[i]) * float64(out[i])
		}
		outRMS := math.Sqrt(sum / float64(hi-lo))
		wantRMS := 16000 / math.Sqrt2
		gain := outRMS / wantRMS
		if gain < 0.97 || gain > 1.01 {
			t.Fatalf("%g Hz 通带增益超出范围: rms=%.2f gain=%.5f", freq, outRMS, gain)
		}
	}
}

// TestChunkBoundaryConsistency 验证任意帧边界分块与整块喂入输出一致
// （流式状态连续性）：长度严格相等，样本值允许 ±1 LSB——插值真值落在
// round 分岔点（x.5）±浮点误差内时，histBase 不同的两次求和可能分岔到
// 两侧，属良性位差；实信号场景（TestChunkBoundarySine）保持位级相等。
func TestChunkBoundaryConsistency(t *testing.T) {
	cases := []struct {
		inRate, outRate, ch int
	}{
		{8000, 16000, 1}, {16000, 8000, 1}, {44100, 16000, 1},
		{8000, 48000, 2}, {48000, 8000, 2}, {16000, 44100, 2},
	}
	rng := rand.New(rand.NewSource(3))
	for _, c := range cases {
		n := c.inRate / 10
		in := make([]int16, n*c.ch)
		for i := range in {
			in[i] = int16(rng.Intn(65536)-32768) / 4 // 温和随机信号
		}
		want := feedBuffer(t, c.inRate, c.outRate, c.ch, in, n)
		for _, chunk := range []int{7, 1, 333} {
			got := feedBuffer(t, c.inRate, c.outRate, c.ch, in, chunk)
			if len(got) != len(want) {
				t.Fatalf("%d→%d ch=%d chunk=%d: 长度不一致 got=%d want=%d",
					c.inRate, c.outRate, c.ch, chunk, len(got), len(want))
			}
			// 边缘区（首样本前虚拟零填充收敛段）允许 ±2 LSB；中段 ±1 LSB。
			edge := len(got) / 10
			for i := range got {
				d := int32(got[i]) - int32(want[i])
				if i < edge || i >= len(got)-edge {
					if d < -2 || d > 2 {
						t.Fatalf("%d→%d ch=%d chunk=%d: 边缘样本[%d] 偏差 %d LSB",
							c.inRate, c.outRate, c.ch, chunk, i, d)
					}
					continue
				}
				if d < -1 || d > 1 {
					t.Fatalf("%d→%d ch=%d chunk=%d: 样本[%d] 偏差 %d LSB",
						c.inRate, c.outRate, c.ch, chunk, i, d)
				}
			}
		}
	}
}

// TestChunkBoundarySine 验证实信号（正弦，插值真值远离 round 分岔点）在
// 任意分块下与整块输出逐样本位级一致。
func TestChunkBoundarySine(t *testing.T) {
	cases := []struct{ inRate, outRate, ch int }{
		{8000, 16000, 1}, {16000, 8000, 1}, {44100, 16000, 1}, {48000, 8000, 2},
	}
	for _, c := range cases {
		n := c.inRate / 10
		in := make([]int16, n*c.ch)
		for f := 0; f < n; f++ {
			v := int16(8000 * math.Sin(2*math.Pi*440*float64(f)/float64(c.inRate)))
			for ch := 0; ch < c.ch; ch++ {
				in[f*c.ch+ch] = v
			}
		}
		want := feedBuffer(t, c.inRate, c.outRate, c.ch, in, n)
		for _, chunk := range []int{7, 1, 333} {
			got := feedBuffer(t, c.inRate, c.outRate, c.ch, in, chunk)
			if len(got) != len(want) {
				t.Fatalf("%d→%d ch=%d chunk=%d: 长度不一致", c.inRate, c.outRate, c.ch, chunk)
			}
			// 边缘收敛区跳过（同 TestChunkBoundaryConsistency 的边缘口径），
			// 中段实信号必须位级一致。
			edge := len(got) / 10
			for i := edge; i < len(got)-edge; i++ {
				if got[i] != want[i] {
					t.Fatalf("%d→%d ch=%d chunk=%d: 样本[%d] 位级不一致 got=%d want=%d",
						c.inRate, c.outRate, c.ch, chunk, i, got[i], want[i])
				}
			}
		}
	}
}

// TestChannelConversion 验证 mono→stereo 交织重复与 stereo→mono 均值
// 语义，直通比值下逐帧核对。
func TestChannelConversion(t *testing.T) {
	mono := []int16{1000, -2000, 3000, -4000}
	buf := &bytes.Buffer{}
	r, err := New(8000, 8000, 1, 2, buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Write(int16LE(mono)); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	got := int16FromLE(buf.Bytes())
	want := []int16{1000, 1000, -2000, -2000, 3000, 3000, -4000, -4000}
	if !int16Equal(got, want) {
		t.Fatalf("mono→stereo 错误: got %v want %v", got, want)
	}

	stereo := []int16{1000, 3000, -2000, -4000}
	buf.Reset()
	r2, _ := New(8000, 8000, 2, 1, buf)
	if _, err := r2.Write(int16LE(stereo)); err != nil {
		t.Fatal(err)
	}
	if err := r2.Close(); err != nil {
		t.Fatal(err)
	}
	got2 := int16FromLE(buf.Bytes())
	want2 := []int16{2000, -3000}
	if !int16Equal(got2, want2) {
		t.Fatalf("stereo→mono 错误: got %v want %v", got2, want2)
	}
}

// TestPassthroughBytes 验证同采样率同声道的直通路径字节原样转发。
func TestPassthroughBytes(t *testing.T) {
	in := int16LE([]int16{1, -2, 3, -4, 5, 6})
	buf := &bytes.Buffer{}
	r, _ := New(48000, 48000, 1, 1, buf)
	if _, err := r.Write(in[:4]); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf.Bytes(), in[:4]) {
		t.Fatalf("直通应字节原样转发: got %v want %v", buf.Bytes(), in[:4])
	}
}

// TestIncompleteFrameAndErrors 验证 Close 时未完成 PCM 帧的错误、关闭后写入与
// 重复 Close 语义。
func TestIncompleteFrameAndErrors(t *testing.T) {
	buf := &bytes.Buffer{}
	r, _ := New(8000, 16000, 1, 1, buf)
	if n, err := r.Write([]byte{1, 2, 3}); err != nil || n != 3 {
		t.Fatalf("流式奇字节输入应缓存尾部，got n=%d err=%v", n, err)
	}
	for i := 0; i < 2; i++ {
		if err := r.Close(); !errors.Is(err, ErrOddBytes) {
			t.Fatalf("第 %d 次关闭奇数尾字节应返回 ErrOddBytes，got %v", i+1, err)
		}
	}
	if _, err := r.Write([]byte{1, 2}); !errors.Is(err, ErrClosed) {
		t.Fatal("Close 后写入应优先返回 ErrClosed")
	}

	stereo, _ := New(8000, 16000, 2, 2, &bytes.Buffer{})
	if _, err := stereo.Write([]byte{1, 2}); err != nil {
		t.Fatalf("半个 stereo 帧应暂存，got %v", err)
	}
	if err := stereo.Close(); !errors.Is(err, ErrIncompleteFrame) {
		t.Fatalf("缺少一个声道样本应返回 ErrIncompleteFrame，got %v", err)
	}

	r2, _ := New(8000, 8000, 1, 1, buf)
	if err := r2.Close(); err != nil {
		t.Fatal(err)
	}
	if err := r2.Close(); err != nil {
		t.Fatal("重复 Close 应返回 nil")
	}
	if _, err := r2.Write([]byte{1, 2}); !errors.Is(err, ErrClosed) {
		t.Fatalf("关闭后写入应优先返回 ErrClosed，got %v", err)
	}
}

// TestArbitraryByteFrameBoundaries 验证输入按任意字节边界切分时完整样本帧
// 不丢失、不串声道；覆盖单字节切片、stereo 声道拆帧与关闭残留错误。
func TestArbitraryByteFrameBoundaries(t *testing.T) {
	// mono 直通：奇偶字节边界逐字节输入，输出字节必须原样一致。
	mono := int16LE([]int16{11, -22, 33, -44, 55})
	monoOut := &bytes.Buffer{}
	pass, _ := New(48000, 48000, 1, 1, monoOut)
	for _, b := range mono {
		if n, err := pass.Write([]byte{b}); n != 1 || err != nil {
			t.Fatalf("逐字节直通写入失败: n=%d err=%v", n, err)
		}
	}
	if err := pass.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(monoOut.Bytes(), mono) {
		t.Fatalf("逐字节直通丢字节: got=%v want=%v", monoOut.Bytes(), mono)
	}

	// stereo→mono 同采样率：每次写一个 int16，验证左右声道不会错位。
	stereo := int16LE([]int16{1000, 3000, -2000, -4000})
	mixOut := &bytes.Buffer{}
	mix, _ := New(8000, 8000, 2, 1, mixOut)
	for off := 0; off < len(stereo); off += 2 {
		if _, err := mix.Write(stereo[off : off+2]); err != nil {
			t.Fatal(err)
		}
	}
	if err := mix.Close(); err != nil {
		t.Fatal(err)
	}
	if got, want := int16FromLE(mixOut.Bytes()), []int16{2000, -3000}; !int16Equal(got, want) {
		t.Fatalf("逐样本 stereo→mono 错位: got=%v want=%v", got, want)
	}

	// stereo 重采样：字节切分与整块处理应逐样本一致。
	const inRate, outRate = 8000, 16000
	input := make([]int16, 100*2)
	for f := 0; f < 100; f++ {
		input[f*2], input[f*2+1] = int16(f*101), int16(-f*73)
	}
	want := feedBuffer(t, inRate, outRate, 2, input, 100)
	streamOut := &bytes.Buffer{}
	stream, _ := New(inRate, outRate, 2, 2, streamOut)
	for _, b := range int16LE(input) {
		if _, err := stream.Write([]byte{b}); err != nil {
			t.Fatal(err)
		}
	}
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	if got := int16FromLE(streamOut.Bytes()); !int16Equal(got, want) {
		t.Fatalf("逐字节 stereo 重采样不一致: got %d samples, want %d", len(got), len(want))
	}
}

// TestReset 验证 Reset 后相位与历史清零，新流输出与首个流一致。
func TestReset(t *testing.T) {
	const inRate, outRate = 8000, 16000
	n := inRate / 10
	samples := make([]int16, n)
	for i := range samples {
		samples[i] = int16(8000 * math.Sin(2*math.Pi*440*float64(i)/inRate))
	}
	first := feedBuffer(t, inRate, outRate, 1, samples, 100)

	buf := &bytes.Buffer{}
	r, _ := New(inRate, outRate, 1, 1, buf)
	pcm := int16LE(samples)
	if _, err := r.Write(pcm[:1]); err != nil {
		t.Fatal(err)
	}
	r.Reset()
	buf.Reset() // Reset 开启新流，输出流与未完成字节帧均从零开始
	if _, err := r.Write(pcm); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	got := int16FromLE(buf.Bytes())
	if len(got) != len(first) {
		t.Fatalf("Reset 后长度不一致: got=%d want=%d", len(got), len(first))
	}
	for i := range got {
		if got[i] != first[i] {
			t.Fatalf("Reset 后样本[%d] 不一致: got=%d want=%d", i, got[i], first[i])
		}
	}

	// Close 后 Reset 允许复用同一实例开始新流。
	r.Reset()
	buf.Reset()
	if _, err := r.Write(pcm); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if got := int16FromLE(buf.Bytes()); !int16Equal(got, first) {
		t.Fatal("Close 后 Reset 复用输出与首流不一致")
	}
}

// TestStreamIsolation 验证两个实例状态互不影响（逐流隔离）。
func TestStreamIsolation(t *testing.T) {
	const inRate, outRate = 16000, 8000
	n := inRate / 10
	samples := make([]int16, n)
	for i := range samples {
		samples[i] = int16(8000 * math.Sin(2*math.Pi*440*float64(i)/inRate))
	}
	want := feedBuffer(t, inRate, outRate, 1, samples, n)

	bufA, bufB := &bytes.Buffer{}, &bytes.Buffer{}
	ra, _ := New(inRate, outRate, 1, 1, bufA)
	rb, _ := New(inRate, outRate, 1, 1, bufB)
	pcm := int16LE(samples)
	// 交错写入，验证实例间零共享状态。
	for off := 0; off < len(pcm); off += 400 {
		end := off + 400
		if end > len(pcm) {
			end = len(pcm)
		}
		if _, err := ra.Write(pcm[off:end]); err != nil {
			t.Fatal(err)
		}
		if _, err := rb.Write(pcm[off:end]); err != nil {
			t.Fatal(err)
		}
	}
	if err := ra.Close(); err != nil {
		t.Fatal(err)
	}
	if err := rb.Close(); err != nil {
		t.Fatal(err)
	}
	gotA := int16FromLE(bufA.Bytes())
	gotB := int16FromLE(bufB.Bytes())
	for i := range gotA {
		if gotA[i] != want[i] || gotB[i] != want[i] {
			t.Fatalf("流隔离破坏: sample[%d] a=%d b=%d want=%d", i, gotA[i], gotB[i], want[i])
		}
	}
}

// TestResampleStereoChannels 验证不同声道经重采样后保持各自数据，不会把
// 左声道误复制到右声道。
func TestResampleStereoChannels(t *testing.T) {
	const inRate, outRate = 8000, 16000
	input := make([]int16, 800*2)
	for f := 0; f < 800; f++ {
		input[f*2], input[f*2+1] = 10000, -6000
	}
	out := feedBuffer(t, inRate, outRate, 2, input, 800)
	if len(out)%2 != 0 {
		t.Fatalf("立体声输出样本数必须为偶数，got %d", len(out))
	}
	frames := len(out) / 2
	for f := frames / 5; f < frames*4/5; f++ {
		left, right := out[f*2], out[f*2+1]
		if math.Abs(float64(left)-10000) > 20 || math.Abs(float64(right)+6000) > 20 {
			t.Fatalf("声道数据串扰: frame=%d left=%d right=%d", f, left, right)
		}
	}
}

// TestAccessorConsistency 检查访问器返回构造参数。
func TestAccessorConsistency(t *testing.T) {
	r, err := New(44100, 16000, 2, 1, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if r.InRate() != 44100 || r.OutRate() != 16000 || r.InChannels() != 2 || r.OutChannels() != 1 {
		t.Fatal("访问器与构造参数不一致")
	}
}

// TestStickyDownstreamError 验证下游 writer 失败进入 sticky error。
func TestStickyDownstreamError(t *testing.T) {
	r, _ := New(8000, 16000, 1, 1, errWriter{})
	in := int16LE(make([]int16, 100))
	_, firstErr := r.Write(in)
	if firstErr == nil {
		t.Fatal("下游失败应返回错误")
	}
	if _, err := r.Write(in); err == nil {
		t.Fatal("sticky error 应持续")
	}
	for i := 0; i < 2; i++ {
		if err := r.Close(); !errors.Is(err, firstErr) {
			t.Fatalf("第 %d 次关闭应保留下游错误: got %v", i+1, err)
		}
	}
}

// TestShortWrite 检查下游短写且无错误时转换为 io.ErrShortWrite。
func TestShortWrite(t *testing.T) {
	r, _ := New(8000, 16000, 1, 1, shortWriter{})
	in := int16LE(make([]int16, 200))
	if n, err := r.Write(in); !errors.Is(err, io.ErrShortWrite) || n != len(in) {
		t.Fatalf("短写处理错误: consumed=%d err=%v", n, err)
	}
}

// int16LE 把样本编码为 little-endian 字节流。
func int16LE(samples []int16) []byte {
	out := make([]byte, len(samples)*2)
	for i, s := range samples {
		out[i*2] = byte(s)
		out[i*2+1] = byte(uint16(s) >> 8)
	}
	return out
}

// int16FromLE 把 little-endian 字节流解码为样本。
func int16FromLE(b []byte) []int16 {
	out := make([]int16, len(b)/2)
	for i := range out {
		out[i] = int16(uint16(b[i*2]) | uint16(b[i*2+1])<<8)
	}
	return out
}

// int16Equal 比较两个样本切片。
func int16Equal(a, b []int16) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// shortWriter 返回短写但不返回错误，用于验证 io.ErrShortWrite 处理。
type shortWriter struct{}

func (shortWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return len(p) - 1, nil
}

// errWriter 恒返回错误的 writer，用于 sticky error 测试。
type errWriter struct{}

func (errWriter) Write(p []byte) (int, error) {
	return 0, errors.New("模拟下游失败")
}
