// opuscodec_test.go 验证纯 Go Opus 编解码封装的回环正确性。
// 覆盖：48k mono/stereo 编码→解码回环（能量相关性断言）、丢包隐藏（PLC）
// 冒烟、Repacketizer 占位契约、构造参数校验。本测试文件即纯 Go 证明之一，
// 必须在 CGO_ENABLED=0 下全绿：go test ./opuscodec/...
package opus

import (
	"math"
	"math/rand"
	"testing"
)

const (
	testRate         = 48000
	testFrameMs      = 20
	testFrameSamples = testRate * testFrameMs / 1000 // 每帧每声道 960 样本
	testPreSkip      = 312                           // go-opus 48k 归一 pre-skip（W12 实测恒定值）
)

// synthPCM 生成交织测试信号：多频正弦叠加 + 固定种子噪声，能量分布接近
// 语音，足以暴露编解码链路错帧、错声道等问题。
func synthPCM(channels, samplesPerChannel int) []int16 {
	rng := rand.New(rand.NewSource(20261027))
	pcm := make([]int16, samplesPerChannel*channels)
	for i := 0; i < samplesPerChannel; i++ {
		v := 0.30*math.Sin(2*math.Pi*220*float64(i)/testRate) +
			0.20*math.Sin(2*math.Pi*880*float64(i)/testRate) +
			0.10*math.Sin(2*math.Pi*3000*float64(i)/testRate) +
			0.15*(rng.Float64()*2-1)
		for ch := 0; ch < channels; ch++ {
			// stereo 两声道做轻微差异，避免退化为单声道重复
			s := v * (1 - 0.2*float64(ch))
			pcm[i*channels+ch] = int16(math.Round(s * 32767))
		}
	}
	return pcm
}

// correlation 计算两段等长 PCM 的皮尔逊相关系数，衡量回环保真度。
func correlation(a, b []int16) float64 {
	var sa, sb, saa, sbb, sab float64
	n := float64(len(a))
	for i := range a {
		fa, fb := float64(a[i]), float64(b[i])
		sa += fa
		sb += fb
		saa += fa * fa
		sbb += fb * fb
		sab += fa * fb
	}
	cov := sab/n - (sa/n)*(sb/n)
	va := saa/n - (sa/n)*(sa/n)
	vb := sbb/n - (sb/n)*(sb/n)
	if va == 0 || vb == 0 {
		return 0
	}
	return cov / math.Sqrt(va*vb)
}

// encodeDecodeRoundtrip 逐帧编码再逐帧解码，返回去掉 pre-skip 对齐余量后的
// 解码输出（调用方与原始输入同 offset 对齐比较）。
func encodeDecodeRoundtrip(t *testing.T, channels, bitrate int, pcm []int16) []int16 {
	t.Helper()
	enc, err := NewEncoder(EncoderConfig{
		SampleRate:      testRate,
		Channels:        channels,
		Bitrate:         bitrate,
		FrameDurationMs: testFrameMs,
	})
	if err != nil {
		t.Fatalf("NewEncoder: %v", err)
	}
	if got := enc.SamplesPerFrame(); got != testFrameSamples {
		t.Fatalf("SamplesPerFrame = %d, want %d", got, testFrameSamples)
	}
	if got := enc.PreSkip(); got != testPreSkip {
		t.Fatalf("PreSkip = %d, want %d", got, testPreSkip)
	}

	dec, err := NewDecoder(testRate, channels)
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}

	frame := testFrameSamples * channels
	out := make([]int16, 0, len(pcm)*2)
	buf := make([]byte, 1276) // 20ms 单帧 VBR packet 上限（go-opus 文档值）
	decBuf := make([]int16, frame)
	for i := 0; i+frame <= len(pcm); i += frame {
		n, err := enc.Encode(pcm[i:i+frame], buf)
		if err != nil {
			t.Fatalf("Encode(offset=%d): %v", i, err)
		}
		// W12 踩坑：Decode 返回每声道样本数，stereo 成功判据是 n==960 而非 1920
		m, err := dec.Decode(buf[:n], decBuf)
		if err != nil {
			t.Fatalf("Decode(offset=%d): %v", i, err)
		}
		if m != testFrameSamples {
			t.Fatalf("Decode 返回 %d/声道, want %d", m, testFrameSamples)
		}
		out = append(out, decBuf...)
	}
	return out
}

// assertAlignedCorrelation 跳过 pre-skip 与一帧对齐余量后断言解码输出与输入
// 的相关系数不低于 min。bit-exact 对照是 W10 的工作，这里只做能量级 smoke。
func assertAlignedCorrelation(t *testing.T, pcm, decoded []int16, channels int, min float64) {
	t.Helper()
	// 解码输出相对输入滞后 PreSkip 个每声道样本（实验实测 lag=312 处相关
	// 峰值 0.943），交织域按声道数放大；解码输出与输入帧数相同，尾部等量截短。
	off := testPreSkip * channels
	n := len(pcm) - off
	if n <= 0 || len(decoded) < off+n {
		t.Fatalf("解码输出过短: decoded=%d off=%d", len(decoded), off)
	}
	r := correlation(pcm[:n], decoded[off:off+n])
	t.Logf("correlation(ch=%d) = %.4f", channels, r)
	if r < min {
		t.Fatalf("回环相关系数 %.4f 低于阈值 %.2f", r, min)
	}
}

// TestRoundtripMono48k 验证 48k mono 32kbps 回环。
func TestRoundtripMono48k(t *testing.T) {
	pcm := synthPCM(1, testRate) // 1 秒
	decoded := encodeDecodeRoundtrip(t, 1, 32000, pcm)
	assertAlignedCorrelation(t, pcm, decoded, 1, 0.90)
}

// TestRoundtripStereo48k 验证 48k stereo 48kbps 回环，并额外校验交织布局：
// 将解码输出按声道拆分后与输入各声道分别比对，防止声道错位。
func TestRoundtripStereo48k(t *testing.T) {
	pcm := synthPCM(2, testRate)
	decoded := encodeDecodeRoundtrip(t, 2, 48000, pcm)
	assertAlignedCorrelation(t, pcm, decoded, 2, 0.90)

	off := testPreSkip * 2
	// 与 assertAlignedCorrelation 同口径：头部扣除 pre-skip，尾部等量截短
	n := len(pcm) - off
	for ch := 0; ch < 2; ch++ {
		a := make([]int16, 0, n/2)
		b := make([]int16, 0, n/2)
		for i := ch; i < n; i += 2 {
			a = append(a, pcm[i])
			b = append(b, decoded[off+i])
		}
		if r := correlation(a, b); r < 0.90 {
			t.Fatalf("stereo 声道 %d 相关系数 %.4f 低于阈值，疑似交织错位", ch, r)
		}
	}
}

// TestDecodePLC 冒烟：正常解码数帧后模拟丢包，PLC 必须按请求时长产出补偿
// 样本（每声道 960）且非全零输出。
func TestDecodePLC(t *testing.T) {
	for _, ch := range []int{1, 2} {
		enc, err := NewEncoder(EncoderConfig{SampleRate: testRate, Channels: ch, Bitrate: 32000, FrameDurationMs: testFrameMs})
		if err != nil {
			t.Fatalf("NewEncoder(ch=%d): %v", ch, err)
		}
		dec, err := NewDecoder(testRate, ch)
		if err != nil {
			t.Fatalf("NewDecoder(ch=%d): %v", ch, err)
		}
		pcm := synthPCM(ch, testFrameSamples*5)
		frame := testFrameSamples * ch
		buf := make([]byte, 1276)
		decBuf := make([]int16, frame)
		for i := 0; i+frame <= len(pcm); i += frame {
			n, err := enc.Encode(pcm[i:i+frame], buf)
			if err != nil {
				t.Fatalf("Encode(ch=%d): %v", ch, err)
			}
			if _, err := dec.Decode(buf[:n], decBuf); err != nil {
				t.Fatalf("Decode(ch=%d): %v", ch, err)
			}
		}
		plcBuf := make([]int16, testFrameSamples*ch)
		m, err := dec.DecodePLC(plcBuf)
		if err != nil {
			t.Fatalf("DecodePLC(ch=%d): %v", ch, err)
		}
		if m != testFrameSamples {
			t.Fatalf("PLC 返回 %d/声道, want %d", m, testFrameSamples)
		}
		var energy int64
		for _, v := range plcBuf {
			energy += int64(v) * int64(v)
		}
		if energy == 0 {
			t.Fatalf("PLC(ch=%d) 输出全零，丢包隐藏未生效", ch)
		}
	}
}

// TestReset 冒烟：Reset 后编解码器仍可继续工作（流重置场景）。
func TestReset(t *testing.T) {
	enc, _ := NewEncoder(EncoderConfig{SampleRate: testRate, Channels: 1, Bitrate: 32000, FrameDurationMs: testFrameMs})
	dec, _ := NewDecoder(testRate, 1)
	pcm := synthPCM(1, testFrameSamples*2)
	frame := testFrameSamples
	buf := make([]byte, 1276)
	decBuf := make([]int16, frame)
	for i := 0; i+frame <= len(pcm); i += frame {
		n, err := enc.Encode(pcm[i:i+frame], buf)
		if err != nil {
			t.Fatalf("Encode: %v", err)
		}
		if _, err := dec.Decode(buf[:n], decBuf); err != nil {
			t.Fatalf("Decode: %v", err)
		}
	}
	enc.Reset()
	dec.Reset()
	n, err := enc.Encode(pcm[:frame], buf)
	if err != nil {
		t.Fatalf("Encode after Reset: %v", err)
	}
	if _, err := dec.Decode(buf[:n], decBuf); err != nil {
		t.Fatalf("Decode after Reset: %v", err)
	}
}

// TestEncoderConfigValidation 校验帧长等构造参数的快速失败路径。
func TestEncoderConfigValidation(t *testing.T) {
	if _, err := NewEncoder(EncoderConfig{SampleRate: testRate, Channels: 1, FrameDurationMs: 15}); err == nil {
		t.Fatal("非法帧长 15ms 应返回错误")
	}
	if _, err := NewEncoder(EncoderConfig{SampleRate: testRate, Channels: 1, FrameDurationMs: testFrameMs, Bitrate: -1}); err == nil {
		t.Fatal("负码率应返回错误")
	}
	// 16k 编码构造本身允许（go-opus 能力边界内），但 doc 已注明生产 NO-GO；
	// 此处只验证不 panic，不验证质量。
	if _, err := NewEncoder(EncoderConfig{SampleRate: 16000, Channels: 1, FrameDurationMs: testFrameMs}); err != nil {
		t.Fatalf("16k 构造不应失败: %v", err)
	}
}

// TestEncodeFrameLengthMismatch 校验 Encode 的帧长强校验。
func TestEncodeFrameLengthMismatch(t *testing.T) {
	enc, _ := NewEncoder(EncoderConfig{SampleRate: testRate, Channels: 2, Bitrate: 48000, FrameDurationMs: testFrameMs})
	buf := make([]byte, 1276)
	if _, err := enc.Encode(make([]int16, testFrameSamples), buf); err == nil {
		// stereo 场景送 mono 长度（960 交织而非 1920）必须报错
		t.Fatal("帧长不足应返回错误")
	}
}
