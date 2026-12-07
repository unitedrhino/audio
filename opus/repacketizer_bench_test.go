// repacketizer_bench_test.go 测量纯 Go Repacketizer 的合并耗时，对照 WB 阶段
// cgo libopus 基线（3×20ms@48k = 2080ns/op、576 B/op、1 allocs/op，见 aisvr
// audio 包 cgo_baseline_bench_test.go）。口径与基线一致：48k mono 同一编码器
// 连续输出 3 个 20ms 包合并为 60ms 包；输入包与输出缓冲在计时外预构造，
// 循环内只做 Reset + Cat×3 + Out（复用实例与缓冲的零分配热路径）。
package opus

import (
	"testing"
)

// BenchmarkPureGoRepacketize3x20ms 测量纯 Go Repacketizer 把同流 3 个 20ms
// 包合并为一个 60ms 包的单次耗时（Reset + 3×Cat + Out）。
func BenchmarkPureGoRepacketize3x20ms(b *testing.B) {
	const frameSamples = 48000 * 20 / 1000 // 每帧 960 样本
	enc, err := NewEncoder(EncoderConfig{SampleRate: 48000, Channels: 1, Bitrate: 32000, FrameDurationMs: 20})
	if err != nil {
		b.Fatalf("创建编码器失败: %v", err)
	}
	pcm := synthPCM(1, frameSamples*3)
	packets := make([][]byte, 3)
	buf := make([]byte, 1276)
	for i := 0; i < 3; i++ {
		n, err := enc.Encode(pcm[i*frameSamples:(i+1)*frameSamples], buf)
		if err != nil {
			b.Fatalf("准备阶段编码失败: %v", err)
		}
		packets[i] = append([]byte(nil), buf[:n]...)
	}
	rp, err := NewRepacketizer()
	if err != nil {
		b.Fatalf("创建 repacketizer 失败: %v", err)
	}
	// 预热并验证 3 包可合法合并（与 cgo 基线同口径：同编码器连续输出保证
	// TOC 一致），失败说明输入构造不满足 repacketizer 约束
	rp.Reset()
	for _, p := range packets {
		if err := rp.Cat(p); err != nil {
			b.Fatalf("预热 Cat 失败: %v", err)
		}
	}
	out := make([]byte, len(packets[0])+len(packets[1])+len(packets[2])+160)
	n, err := rp.Out(out)
	if err != nil {
		b.Fatalf("预热 Out 失败: %v", err)
	}
	b.SetBytes(int64(n)) // 吞吐口径：每次合并产出的 60ms 包字节数
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rp.Reset()
		for _, p := range packets {
			if err := rp.Cat(p); err != nil {
				b.Fatalf("Cat 失败: %v", err)
			}
		}
		if _, err := rp.Out(out); err != nil {
			b.Fatalf("Out 失败: %v", err)
		}
	}
}
