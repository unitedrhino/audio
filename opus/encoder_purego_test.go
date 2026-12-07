//go:build linux

// encoder_purego_test.go 验证 purego libopus 编码轨（TASK-151 W14 前置）：
// CGO_ENABLED=0 下真实 dlopen 系统 libopus 并编码，覆盖 16k SILK/WB 模式落点、
// 与 go-opus（CELT 版内核的解码器）交叉解码回环、构造校验、错误语义、Reset 与
// Close 生命周期。本文件在 CGO_ENABLED=0/1 下均可运行（解码侧 go-opus 纯 Go）。
package opus

import (
	"math"
	"math/rand"
	"sync"
	"testing"
)

// pgVoicePCM 生成固定种子下的模拟语音 PCM（多频正弦叠加小幅伪随机噪声，口径
// 对齐 audio 包对照测试），sampleRate 作为频率折算基准保证 16k 输入频谱合理。
func pgVoicePCM(samples, sampleRate int, seed int64) []int16 {
	rng := rand.New(rand.NewSource(seed))
	pcm := make([]int16, samples)
	for i := range pcm {
		t := float64(i) / float64(sampleRate)
		v := 0.30*math.Sin(2*math.Pi*220*t) +
			0.25*math.Sin(2*math.Pi*440*t) +
			0.20*math.Sin(2*math.Pi*880*t) +
			0.05*(rng.Float64()*2-1)
		pcm[i] = int16(v * 32767)
	}
	return pcm
}

// TestPuregoEncoderConfigValidation 构造校验：非法采样率/帧长/声道/码率/复杂度
// 均显式报错（对齐 CELT 版能力边界语义）。
func TestPuregoEncoderConfigValidation(t *testing.T) {
	cases := []struct {
		name string
		cfg  EncoderConfig
	}{
		{"采样率 32000 非 libopus 输入档位", EncoderConfig{SampleRate: 32000, Channels: 1, FrameDurationMs: 20}},
		{"采样率 0", EncoderConfig{Channels: 1, FrameDurationMs: 20}},
		{"帧长 2.5ms 不收录", EncoderConfig{SampleRate: 16000, Channels: 1, FrameDurationMs: 2}},
		{"帧长 0", EncoderConfig{SampleRate: 16000, Channels: 1}},
		{"声道 3", EncoderConfig{SampleRate: 16000, Channels: 3, FrameDurationMs: 20}},
		{"声道 0", EncoderConfig{SampleRate: 16000, FrameDurationMs: 20}},
		{"负码率", EncoderConfig{SampleRate: 16000, Channels: 1, FrameDurationMs: 20, Bitrate: -1}},
		{"复杂度 11 超上限", EncoderConfig{SampleRate: 16000, Channels: 1, FrameDurationMs: 20, Complexity: 11}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			enc, err := NewPuregoEncoder(tc.cfg)
			if err == nil {
				enc.Close()
				t.Fatalf("期望报错，实际成功")
			}
			t.Logf("拒绝: %v", err)
		})
	}
}

// TestPuregoEncoderDlopenFailureSemantic 显式配置错误路径：OPUS_PUREGO_LIB 指向
// 不存在的路径时 NewPuregoEncoder 必须显式报错（含部署提示），不回退默认探测、
// 不静默降级。
func TestPuregoEncoderDlopenFailureSemantic(t *testing.T) {
	t.Setenv(PuregoLibEnv, "/nonexistent/libopus-does-not-exist.so")
	puregoLibOnce = resetOnceForTest() // 重置包级缓存使环境变量在测试中生效
	puregoLibErr = nil
	defer func() {
		puregoLibOnce = resetOnceForTest() // 恢复默认探测，避免污染其他用例
		puregoLibErr = nil
	}()
	_, err := NewPuregoEncoder(EncoderConfig{SampleRate: 16000, Channels: 1, FrameDurationMs: 20})
	if err == nil {
		t.Fatalf("显式指定不存在的 libopus 路径必须报错")
	}
	t.Logf("失败语义: %v", err)
}

// resetOnceForTest 返回全新的 sync.Once 值（测试专用的包级加载缓存重置辅助）。
func resetOnceForTest() sync.Once { return sync.Once{} }

// TestPuregoEncoder16kRoundtrip 16k mono 编码 → go-opus 解码器（CELT 版内核的
// 纯 Go 解码侧）交叉解码回环：帧长/pre-skip 正确、能量相关达阈、TOC config
// 落在 SILK/WB 段（W12 结论：16k 必须走 SILK/WB，CELT NO-GO）。
func TestPuregoEncoder16kRoundtrip(t *testing.T) {
	const (
		rate       = 16000
		frameMs    = 20
		samples    = rate * frameMs / 1000 // 320
		frames     = 100
		bitrate    = 24000 // W12 主口径 16k@24kbps
		preSkip48k = 312   // W12 实测 16k 规范 pre-skip（104@16k 归一 48k）
	)
	enc, err := NewPuregoEncoder(EncoderConfig{SampleRate: rate, Channels: 1, FrameDurationMs: frameMs, Bitrate: bitrate})
	if err != nil {
		t.Fatalf("NewPuregoEncoder: %v", err)
	}
	defer enc.Close()
	if got := enc.SamplesPerFrame(); got != samples {
		t.Fatalf("SamplesPerFrame = %d, want %d", got, samples)
	}
	if got := enc.PreSkip(); got != preSkip48k {
		t.Fatalf("PreSkip = %d, want %d（W12 口径 48k 归一）", got, preSkip48k)
	}

	dec, err := NewDecoder(rate, 1)
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	pcm := pgVoicePCM(samples*frames, rate, 0x51EED16)
	buf := make([]byte, 1276)
	decoded := make([]int16, 0, samples*frames)
	totalBytes := 0
	for f := 0; f < frames; f++ {
		n, err := enc.Encode(pcm[f*samples:(f+1)*samples], buf)
		if err != nil {
			t.Fatalf("Encode frame %d: %v", f, err)
		}
		totalBytes += n
		if f == 0 {
			config := int(buf[0] >> 3)
			t.Logf("首帧 TOC config=%d", config)
			// TOC config 8..11 = SILK WB（10/20/40/60ms）；落到 CELT 段
			// （12..15）或 SILK MB/NB 段（0..7）即违背 W12 16k 决策。
			if config < 8 || config > 11 {
				t.Fatalf("16k 编码未走 SILK/WB：TOC config=%d（期望 8..11，CELT 为 12..15）", config)
			}
		}
		out := make([]int16, samples)
		m, err := dec.Decode(buf[:n], out)
		if err != nil {
			t.Fatalf("Decode frame %d: %v", f, err)
		}
		if m != samples {
			t.Fatalf("Decode 返回 %d/声道, want %d", m, samples)
		}
		decoded = append(decoded, out...)
	}
	t.Logf("%d 帧 %d 字节，实测码率 %.1f kbps（设定 %d kbps，constrained VBR 实际低于设定属预期）",
		frames, totalBytes, float64(totalBytes)*8/float64(frames*frameMs)/1000, bitrate/1000)

	// 能量相关断言：跳过 pre-skip 对齐后与输入相关（交叉引擎解码侧，
	// libopus SILK 编码 + go-opus 定点 SILK 解码，阈值取与 CELT 版回环一致的量级）。
	off := preSkip48k * rate / 48000 // 解码输出在 16k 域滞后 104 样本
	sig := pcm[:len(pcm)-off]
	r := correlation(sig, decoded[off:])
	t.Logf("correlation = %.4f", r)
	if r < 0.9 {
		t.Fatalf("16k 回环相关系数 %.4f 低于阈值 0.90", r)
	}
}

// TestPuregoEncoder60msFrame 16k 60ms 帧（W12 另一主口径）：长帧编码可行，
// TOC 仍落 SILK/WB 段，go-opus 解码侧每声道样本数正确。
func TestPuregoEncoder60msFrame(t *testing.T) {
	const (
		rate    = 16000
		frameMs = 60
		samples = rate * frameMs / 1000 // 960
	)
	enc, err := NewPuregoEncoder(EncoderConfig{SampleRate: rate, Channels: 1, FrameDurationMs: frameMs, Bitrate: 24000})
	if err != nil {
		t.Fatalf("NewPuregoEncoder: %v", err)
	}
	defer enc.Close()
	dec, err := NewDecoder(rate, 1)
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	pcm := pgVoicePCM(samples*3, rate, 0x60EE16)
	buf := make([]byte, 4000) // 60ms 多子帧 packet 预算放宽
	for f := 0; f < 3; f++ {
		n, err := enc.Encode(pcm[f*samples:(f+1)*samples], buf)
		if err != nil {
			t.Fatalf("Encode frame %d: %v", f, err)
		}
		config := int(buf[0] >> 3)
		if config < 8 || config > 11 {
			t.Fatalf("60ms 帧未走 SILK/WB：TOC config=%d", config)
		}
		m, err := dec.Decode(buf[:n], make([]int16, samples))
		if err != nil {
			t.Fatalf("Decode frame %d: %v", f, err)
		}
		if m != samples {
			t.Fatalf("Decode 返回 %d/声道, want %d", m, samples)
		}
	}
}

// TestPuregoEncoderErrorSemantics 帧长不符与空输出缓冲的报错语义（对齐 CELT 版
// Encode 强校验），以及 Close 后调用安全（Encode 显式报错、Close/Reset 幂等）。
func TestPuregoEncoderErrorSemantics(t *testing.T) {
	enc, err := NewPuregoEncoder(EncoderConfig{SampleRate: 16000, Channels: 1, FrameDurationMs: 20})
	if err != nil {
		t.Fatalf("NewPuregoEncoder: %v", err)
	}
	if _, err := enc.Encode(make([]int16, 319), make([]byte, 1276)); err == nil {
		t.Fatalf("帧长不符必须报错")
	}
	if _, err := enc.Encode(make([]int16, 320), nil); err == nil {
		t.Fatalf("空输出缓冲必须报错")
	}
	enc.Close()
	if _, err := enc.Encode(make([]int16, 320), make([]byte, 1276)); err == nil {
		t.Fatalf("Close 后 Encode 必须报错")
	}
	enc.Close() // 重复 Close 不 panic
	enc.Reset() // Reset 空操作不 panic
}

// TestPuregoEncoderResetState Reset 语义：消费若干帧后 Reset，重编首帧与全新
// 编码器输出字节级一致（libopus OPUS_RESET_STATE），配置保持不变。
func TestPuregoEncoderResetState(t *testing.T) {
	const samples = 320
	pcm := pgVoicePCM(samples*4, 16000, 0x7EE716)
	encodeFirst := func(enc *PuregoEncoder, stream []int16) [][]byte {
		t.Helper()
		buf := make([]byte, 1276)
		var packets [][]byte
		for i := 0; i < len(stream)/samples; i++ {
			n, err := enc.Encode(stream[i*samples:(i+1)*samples], buf)
			if err != nil {
				t.Fatalf("Encode: %v", err)
			}
			packets = append(packets, append([]byte(nil), buf[:n]...))
		}
		return packets
	}
	fresh, err := NewPuregoEncoder(EncoderConfig{SampleRate: 16000, Channels: 1, FrameDurationMs: 20, Bitrate: 24000})
	if err != nil {
		t.Fatalf("NewPuregoEncoder: %v", err)
	}
	defer fresh.Close()
	basis := encodeFirst(fresh, pcm)

	resetTrack, err := NewPuregoEncoder(EncoderConfig{SampleRate: 16000, Channels: 1, FrameDurationMs: 20, Bitrate: 24000})
	if err != nil {
		t.Fatalf("NewPuregoEncoder: %v", err)
	}
	defer resetTrack.Close()
	_ = encodeFirst(resetTrack, pcm) // 消费全部帧建立历史状态
	resetTrack.Reset()
	again := encodeFirst(resetTrack, pcm[:samples*2])
	for i := 0; i < 2; i++ {
		if string(basis[i]) != string(again[i]) {
			t.Fatalf("Reset 后第 %d 帧与全新编码器输出不一致（Reset 语义失效）", i)
		}
	}
}

// TestPuregoEncoderStereo48k 非主规格冒烟：48k stereo 走 purego 轨同样可用
// （生产 48k 分流到 CELT 版，本用例仅验证采样率通用性）。
func TestPuregoEncoderStereo48k(t *testing.T) {
	enc, err := NewPuregoEncoder(EncoderConfig{SampleRate: 48000, Channels: 2, FrameDurationMs: 20})
	if err != nil {
		t.Fatalf("NewPuregoEncoder: %v", err)
	}
	defer enc.Close()
	if got := enc.SamplesPerFrame(); got != 960 {
		t.Fatalf("SamplesPerFrame = %d, want 960", got)
	}
	if got := enc.PreSkip(); got != 312 {
		t.Fatalf("PreSkip = %d, want 312", got)
	}
	dec, err := NewDecoder(48000, 2)
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	frame := 960 * 2
	pcm := pgVoicePCM(frame*2, 48000, 0x70E0)
	buf := make([]byte, 1276)
	for f := 0; f < 2; f++ {
		n, err := enc.Encode(pcm[f*frame:(f+1)*frame], buf)
		if err != nil {
			t.Fatalf("Encode frame %d: %v", f, err)
		}
		m, err := dec.Decode(buf[:n], make([]int16, 960*2))
		if err != nil {
			t.Fatalf("Decode frame %d: %v", f, err)
		}
		if m != 960 {
			t.Fatalf("Decode 返回 %d/声道, want 960", m)
		}
	}
}
