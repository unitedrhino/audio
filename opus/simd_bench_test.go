//go:build amd64

// 文件说明：tphakala/simd 档位对照基准（TASK-151 性能补测）。
// go-opus 内部的卷积/FFT/重采样热核经 tphakala/simd 分发，运行时按 CPU
// 能力自动选档；SIMD_DISABLE 环境变量可屏蔽档位。本文件提供三档对照
// （默认全开 / SIMD_DISABLE=avx 降 SSE 层 / SIMD_DISABLE=all 强制标量），
// 由外部脚本分进程运行后取中位数对比，量化 SIMD 对编解码吞吐的贡献。
package opus

import (
	"fmt"
	"os"
	"testing"

	"github.com/tphakala/simd/cpu"
)

// simdTier 返回当前进程实际生效的 SIMD 档位说明（写入 bench 输出便于核对）。
func simdTier() string {
	disabled := os.Getenv("SIMD_DISABLE")
	if disabled == "" {
		disabled = "无（自动最优）"
	}
	return fmt.Sprintf("SIMD_DISABLE=%s, cpu=%s", disabled, cpu.Info())
}

// benchDecode16k 单声道 16k 20ms 帧解码（语音 ASR 输入口径）。
func BenchmarkSimdDecode16k(b *testing.B) {
	dec, err := NewDecoder(16000, 1)
	if err != nil {
		b.Fatal(err)
	}
	enc, err := NewEncoder(EncoderConfig{SampleRate: 48000, Channels: 1, Bitrate: 64000, FrameDurationMs: 20})
	if err != nil {
		b.Fatal(err)
	}
	// 16k 解码输入用 48k 编码器产出的下行码流（服务真实形态），帧长 20ms
	pcm := make([]int16, 960)
	opusBuf := make([]byte, 400)
	n, err := enc.Encode(pcm, opusBuf)
	if err != nil {
		b.Fatal(err)
	}
	packet := append([]byte(nil), opusBuf[:n]...)
	out := make([]int16, 960)
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := dec.Decode(packet, out); err != nil {
			b.Fatal(err)
		}
	}
}

// benchDecode48k 立体声 48k 20ms 帧解码（会议混音解码腿口径）。
func BenchmarkSimdDecode48k(b *testing.B) {
	dec, err := NewDecoder(48000, 2)
	if err != nil {
		b.Fatal(err)
	}
	enc, err := NewEncoder(EncoderConfig{SampleRate: 48000, Channels: 2, Bitrate: 64000, FrameDurationMs: 20})
	if err != nil {
		b.Fatal(err)
	}
	pcm := make([]int16, 1920)
	for i := range pcm {
		pcm[i] = int16((i%97)*300 - 15000)
	}
	opusBuf := make([]byte, 800)
	n, err := enc.Encode(pcm, opusBuf)
	if err != nil {
		b.Fatal(err)
	}
	packet := append([]byte(nil), opusBuf[:n]...)
	out := make([]int16, 1920)
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := dec.Decode(packet, out); err != nil {
			b.Fatal(err)
		}
	}
}

// benchEncode48k 单声道 48k 20ms 编码（混音重编码口径，48k CELT 是 W12 GO 场景）。
func BenchmarkSimdEncode48k(b *testing.B) {
	enc, err := NewEncoder(EncoderConfig{SampleRate: 48000, Channels: 1, Bitrate: 32000, FrameDurationMs: 20})
	if err != nil {
		b.Fatal(err)
	}
	pcm := make([]int16, 960)
	for i := range pcm {
		pcm[i] = int16((i%89)*320 - 14000)
	}
	opusBuf := make([]byte, 400)
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := enc.Encode(pcm, opusBuf); err != nil {
			b.Fatal(err)
		}
	}
}

// benchEncode16kPurego purego 轨 16k 编码（TTS 输出口径，SILK 路径）。
func BenchmarkSimdEncode16kPurego(b *testing.B) {
	enc, err := NewPuregoEncoder(EncoderConfig{SampleRate: 16000, Channels: 1, Bitrate: 24000, FrameDurationMs: 20})
	if err != nil {
		b.Skip("purego 轨不可用（libopus 缺失）: ", err)
	}
	defer enc.Close()
	pcm := make([]int16, 320)
	for i := range pcm {
		pcm[i] = int16((i%83)*350 - 13000)
	}
	opusBuf := make([]byte, 400)
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := enc.Encode(pcm, opusBuf); err != nil {
			b.Fatal(err)
		}
	}
}

// TestSimdTierInfo 输出当前进程 SIMD 档位（三档对照的档位凭证）。
func TestSimdTierInfo(t *testing.T) {
	t.Log("档位:", simdTier())
}
