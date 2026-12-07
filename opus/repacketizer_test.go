// repacketizer_test.go 验证纯 Go Opus Repacketizer 的码流级行为。
// 覆盖：code 0/1/2/3 各封装形态的字节级期望输出（手工推导）、多帧输入 packet
// 拆帧、同 config 不同 code 混合追加、120ms/48 帧边界、错误分类（errors.Is）、
// Out 状态保留与 Reset 复用、输出缓冲不足不半写、malformed 输入鲁棒性
// （随机/截断/位翻转不 panic）。本文件必须在 CGO_ENABLED=0 下全绿。
package opus

import (
	"bytes"
	"errors"
	"math/rand"
	"testing"
)

// catPackets 依次追加 packets，任一失败即测试失败。
func catPackets(t *testing.T, rp Repacketizer, packets ...[]byte) {
	t.Helper()
	for i, p := range packets {
		if err := rp.Cat(p); err != nil {
			t.Fatalf("Cat(#%d, len=%d): %v", i, len(p), err)
		}
	}
}

// repeatPkt 生成 n 份内容相同的 packet 序列（bytes.Repeat 仅支持 []byte）。
func repeatPkt(pkt []byte, n int) [][]byte {
	out := make([][]byte, n)
	for i := range out {
		out[i] = pkt
	}
	return out
}

// mustOut 输出合并包并返回实际字节；buf 容量不足时直接失败。
func mustOut(t *testing.T, rp Repacketizer, size int) []byte {
	t.Helper()
	buf := make([]byte, size)
	n, err := rp.Out(buf)
	if err != nil {
		t.Fatalf("Out: %v", err)
	}
	return buf[:n]
}

// TestRepacketizerEncodings 表驱动锁定各封装形态的字节级输出。
// TOC 速查：0x00 = config 0（SILK 10ms mono，code 0）；0x08 = config 1
// （SILK 20ms mono）；0x18 = config 3（SILK 60ms mono）；0x80 = config 16
// （CELT 2.5ms mono）；0x98 = config 19（CELT 20ms mono）。
func TestRepacketizerEncodings(t *testing.T) {
	cases := []struct {
		name    string
		packets [][]byte
		want    []byte // 期望合并包字节（nil 表示只验证不报错，不做字节断言）
	}{
		{
			// 单帧直透：code 0 保持，帧数据原样
			name:    "单帧code0直通",
			packets: [][]byte{{0x00, 1, 2, 3}},
			want:    []byte{0x00, 1, 2, 3},
		},
		{
			// 两等长帧 → code 1，无长度字段
			name:    "两等长帧code1",
			packets: [][]byte{{0x00, 1, 2}, {0x00, 3, 4}},
			want:    []byte{0x01, 1, 2, 3, 4},
		},
		{
			// 两不等长帧 → code 2，首帧长度 <252 占 1 字节
			name:    "两不等长帧code2",
			packets: [][]byte{{0x00, 1, 2}, {0x00, 3, 4, 5}},
			want:    []byte{0x02, 2, 1, 2, 3, 4, 5},
		},
		{
			// code 2 首帧长度 ≥252：300 = 4*12 + 252 → 字节 {252, 12}
			name: "code2首帧300字节双字节长度",
			packets: [][]byte{
				append([]byte{0x00}, bytes.Repeat([]byte{0xAA}, 300)...),
				append([]byte{0x00}, bytes.Repeat([]byte{0xBB}, 200)...),
			},
			// [0]=0x00|0x02, [1]=252, [2]=12, 后接 300B 首帧 + 200B 次帧
			want: append([]byte{0x02, 252, 12},
				append(bytes.Repeat([]byte{0xAA}, 300), bytes.Repeat([]byte{0xBB}, 200)...)...),
		},
		{
			// 三帧不等长 → code 3 VBR：帧计数字节 0x80|3，码表 1、2
			name:    "三帧VBR码表",
			packets: [][]byte{{0x00, 10}, {0x00, 20, 21}, {0x00, 30, 31, 32}},
			want:    []byte{0x03, 0x83, 0x01, 0x02, 10, 20, 21, 30, 31, 32},
		},
		{
			// 三帧等长 → code 3 CBR：无码表
			name:    "三帧CBR无码表",
			packets: [][]byte{{0x7C, 9, 9}, {0x7C, 8, 8}, {0x7C, 7, 7}},
			want:    []byte{0x7F, 0x03, 9, 9, 8, 8, 7, 7},
		},
		{
			// 输入混用 code（code 0 + code 1 packet）：高 6 位一致即可；
			// 拆出 3 个等长帧 → code 3 CBR
			name:    "同config混合code输入",
			packets: [][]byte{{0x00, 1, 2}, {0x01, 3, 4, 5, 6}},
			want:    []byte{0x03, 0x03, 1, 2, 3, 4, 5, 6},
		},
		{
			// 输入本身是多帧 code 3 packet：拆帧后重新封装（帧长不等仍为 VBR，
			// 且与输入逐字节一致，验证拆帧-重组往返无损）
			name:    "多帧输入拆帧重组",
			packets: [][]byte{{0x03, 0x83, 0x01, 0x02, 10, 20, 21, 30, 31, 32}},
			want:    []byte{0x03, 0x83, 0x01, 0x02, 10, 20, 21, 30, 31, 32},
		},
		{
			// 零长帧（DTX）等长 → code 1 退化为纯 TOC 单字节包
			name:    "零长帧code1",
			packets: [][]byte{{0x80}, {0x80}},
			want:    []byte{0x81},
		},
		{
			// code 3 CBR 输入含 padding：帧计数字节 0x41（1 帧 + padding 标志），
			// 描述符 0x01 声明 1 字节 padding；padding 字节丢弃、帧照常拆分
			name:    "输入padding丢弃",
			packets: [][]byte{{0x03, 0x41, 0x01, 7, 0}},
			want:    []byte{0x00, 7},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rp, err := NewRepacketizer()
			if err != nil {
				t.Fatalf("NewRepacketizer: %v", err)
			}
			catPackets(t, rp, tc.packets...)
			got := mustOut(t, rp, 4096)
			if tc.want != nil && !bytes.Equal(got, tc.want) {
				t.Fatalf("输出不一致:\n got  %v\n want %v", got, tc.want)
			}
		})
	}
}

// TestRepacketizerMaxFrames48 验证 2.5ms 帧 × 48 = 120ms 恰好达到上限：
// 48 帧合法（合并为 2 字节 code 3 CBR 包），第 49 帧拒绝。
func TestRepacketizerMaxFrames48(t *testing.T) {
	rp, _ := NewRepacketizer()
	pkt := []byte{0x80} // CELT 2.5ms mono，零长 DTX 帧
	catPackets(t, rp, repeatPkt(pkt, 48)...)
	if got := mustOut(t, rp, 16); !bytes.Equal(got, []byte{0x83, 48}) {
		t.Fatalf("48 帧合并输出 = %v, want [0x83 48]", got)
	}
	if err := rp.Cat(pkt); !errors.Is(err, ErrTooLong) {
		t.Fatalf("第 49 帧应报 ErrTooLong, got %v", err)
	}
}

// TestRepacketizerDurationBoundary 验证 120ms 上限按单帧时长折算：
// 20ms 帧第 6 个恰好 120ms 合法、第 7 个拒绝；60ms 帧第 2 个合法、第 3 个拒绝。
func TestRepacketizerDurationBoundary(t *testing.T) {
	t.Run("20ms帧6合7拒", func(t *testing.T) {
		rp, _ := NewRepacketizer()
		pkt := []byte{0x98, 1} // CELT 20ms mono
		catPackets(t, rp, repeatPkt(pkt, 6)...)
		if _, err := rp.Out(make([]byte, 4096)); err != nil {
			t.Fatalf("6×20ms=120ms 应可合并: %v", err)
		}
		if err := rp.Cat(pkt); !errors.Is(err, ErrTooLong) {
			t.Fatalf("7×20ms 应报 ErrTooLong, got %v", err)
		}
	})
	t.Run("60ms帧2合3拒", func(t *testing.T) {
		rp, _ := NewRepacketizer()
		pkt := []byte{0x18, 1} // SILK 60ms mono
		catPackets(t, rp, repeatPkt(pkt, 2)...)
		if err := rp.Cat(pkt); !errors.Is(err, ErrTooLong) {
			t.Fatalf("3×60ms 应报 ErrTooLong, got %v", err)
		}
	})
}

// TestRepacketizerErrors 锁定错误分类与失败不污染状态。
func TestRepacketizerErrors(t *testing.T) {
	rp, _ := NewRepacketizer()

	if _, err := rp.Out(make([]byte, 16)); !errors.Is(err, ErrNoFrames) {
		t.Fatalf("空实例 Out 应报 ErrNoFrames, got %v", err)
	}
	if err := rp.Cat(nil); !errors.Is(err, ErrInvalidPacket) {
		t.Fatalf("Cat(nil) 应报 ErrInvalidPacket, got %v", err)
	}
	if err := rp.Cat([]byte{}); !errors.Is(err, ErrInvalidPacket) {
		t.Fatalf("Cat(空) 应报 ErrInvalidPacket, got %v", err)
	}
	catPackets(t, rp, []byte{0x00, 1, 2})
	// config/声道不一致（0x08 与 0x00 高 6 位不同）
	if err := rp.Cat([]byte{0x08, 3}); !errors.Is(err, ErrConfigMismatch) {
		t.Fatalf("config 不一致应报 ErrConfigMismatch, got %v", err)
	}
	// 立体声标志不一致同样拒绝（0x04 = 同 config 但 stereo）
	if err := rp.Cat([]byte{0x04, 3}); !errors.Is(err, ErrConfigMismatch) {
		t.Fatalf("stereo 不一致应报 ErrConfigMismatch, got %v", err)
	}
	// malformed 变体：code 3 缺帧计数字节 / code 2 长度越界 / code 1 奇数字节
	for i, bad := range [][]byte{
		{0x03},
		{0x02, 200, 1, 2},        // 声明首帧 200 字节，实际仅 2
		{0x01, 1, 2, 3},          // 奇数 payload 无法等分
		{0x03, 0x00},             // 帧数为 0
		{0x03, 0xC1, 0xFF, 0xFF}, // padding 描述符吃穿包长
	} {
		if err := rp.Cat(bad); !errors.Is(err, ErrInvalidPacket) {
			t.Errorf("malformed[%d] %v 应报 ErrInvalidPacket, got %v", i, bad, err)
		}
	}
	// 以上失败均不得影响已追加状态：仍能输出首包内容
	if got := mustOut(t, rp, 16); !bytes.Equal(got, []byte{0x00, 1, 2}) {
		t.Fatalf("失败 Cat 后状态应保持不变, got %v", got)
	}
	// 输出缓冲不足：报 ErrBufferTooSmall 且 out 不被半写
	catPackets(t, rp, []byte{0x00, 3, 4, 5, 6})
	buf := make([]byte, 5)
	n, err := rp.Out(buf)
	if !errors.Is(err, ErrBufferTooSmall) {
		t.Fatalf("缓冲不足应报 ErrBufferTooSmall, got n=%d err=%v", n, err)
	}
	if !bytes.Equal(buf, make([]byte, 5)) {
		t.Fatalf("失败 Out 不得改写输出缓冲, got %v", buf)
	}
}

// TestRepacketizerStateSemantics 验证 Out 后状态保留（可继续追加、重复输出
// 一致）与 Reset 后可换新配置复用。
func TestRepacketizerStateSemantics(t *testing.T) {
	rp, _ := NewRepacketizer()
	catPackets(t, rp, []byte{0x00, 1, 2}, []byte{0x00, 3, 4})
	first := mustOut(t, rp, 64)
	again := mustOut(t, rp, 64)
	if !bytes.Equal(first, again) {
		t.Fatalf("重复 Out 结果不一致: %v vs %v", first, again)
	}
	// Out 后继续追加同 config 包：3 帧（2/2/1 字节）不等长 → code 3 VBR
	catPackets(t, rp, []byte{0x00, 5})
	merged := mustOut(t, rp, 64)
	want := []byte{0x03, 0x83, 0x02, 0x02, 1, 2, 3, 4, 5}
	if !bytes.Equal(merged, want) {
		t.Fatalf("Out 后继续 Cat 合并 = %v, want %v", merged, want)
	}
	// Reset 后可换配置
	rp.Reset()
	catPackets(t, rp, []byte{0x98, 7}) // CELT 20ms mono，与之前 config 不同
	if got := mustOut(t, rp, 64); !bytes.Equal(got, []byte{0x98, 7}) {
		t.Fatalf("Reset 后换配置 = %v, want [0x98 7]", got)
	}
}

// TestRepacketizerRobustness 鲁棒性：随机/截断/位翻转输入只允许成功或返回
// error，绝不 panic。固定种子保证可复现。
func TestRepacketizerRobustness(t *testing.T) {
	rng := rand.New(rand.NewSource(20261027))
	rp, _ := NewRepacketizer()

	// 随机字节流：任意长度、任意内容
	for i := 0; i < 20000; i++ {
		rp.Reset()
		n := rng.Intn(70)
		pkt := make([]byte, n)
		rng.Read(pkt)
		func() {
			defer func() {
				if p := recover(); p != nil {
					t.Fatalf("随机输入 panic: %q: %v", pkt, p)
				}
			}()
			_ = rp.Cat(pkt) // 成功与否皆可，只验不 panic
			_, _ = rp.Out(make([]byte, 4096))
		}()
	}

	// 合法包的全前缀截断 + 单字节位翻转
	valid := [][]byte{
		{0x03, 0x83, 0x01, 0x02, 10, 20, 21, 30, 31, 32}, // code 3 VBR
		{0x03, 0x43, 0x01, 0xFF, 0x00, 7},                // code 3 带 padding 描述符
		{0x01, 3, 4, 5, 6},                               // code 1
		{0x02, 1, 3, 4, 5},                               // code 2
	}
	for _, pkt := range valid {
		for l := 0; l <= len(pkt); l++ {
			func() {
				defer func() {
					if p := recover(); p != nil {
						t.Fatalf("截断输入 panic: %q[:%d]: %v", pkt, l, p)
					}
				}()
				rp.Reset()
				_ = rp.Cat(pkt[:l])
			}()
		}
		for i := 0; i < len(pkt)*8; i++ {
			mut := bytes.Clone(pkt)
			mut[i/8] ^= 1 << (i % 8)
			func() {
				defer func() {
					if p := recover(); p != nil {
						t.Fatalf("位翻转输入 panic: %q: %v", mut, p)
					}
				}()
				rp.Reset()
				_ = rp.Cat(mut)
				_, _ = rp.Out(make([]byte, 4096))
			}()
		}
	}
}

// FuzzRepacketizerCatOut 以 fuzz 形式补充鲁棒性回归；`go test` 正常执行时
// 仅跑种子语料，`go test -fuzz` 时进行完整模糊测试。
func FuzzRepacketizerCatOut(f *testing.F) {
	f.Add([]byte{0x03, 0x83, 0x01, 0x02, 10, 20, 21, 30, 31, 32})
	f.Add([]byte{0x02, 200, 1, 2})
	f.Add([]byte{0x80})
	f.Fuzz(func(t *testing.T, pkt []byte) {
		rp, err := NewRepacketizer()
		if err != nil {
			t.Skip()
		}
		if err := rp.Cat(pkt); err == nil {
			if n, err := rp.Out(make([]byte, 4096)); err == nil && n <= 0 {
				t.Fatalf("成功 Out 返回非正长度 %d", n)
			}
		}
	})
}
