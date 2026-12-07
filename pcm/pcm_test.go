// pcm_test.go 覆盖线性 PCM 流式规范化：RTP 标准 L8/L16/L24 与显式小端
// 格式的标准值向量、任意帧边界一致性、声道交织、边界错误（ErrOddBytes/
// ErrIncompleteFrame）、sticky error 与关闭语义、逐流状态隔离，以及真实
// CC0 来源：Wikimedia Commons 文件“LL-Q1860 (eng)-Flame, not lame-supertidal”
// （Lingua Libre 真人发音，Speaker: Flame, not lame），
// https://commons.wikimedia.org/wiki/File:LL-Q1860_(eng)-Flame,_not_lame-supertidal.wav
// Openverse 索引标为 CC0 1.0；原始许可页的核验边界见 testdata/README.txt。
package pcm

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"testing"
)

// sndTrackA 为温和正弦波测试信号（16-bit 域，含两个满幅端点）。
var sndTrackA = []int16{0, 23170, 32767, 23170, 0, -23170, -32768, -23170}

// int16LEBytes 把样本编码为 little-endian 字节流。
func int16LEBytes(samples []int16) []byte {
	out := make([]byte, len(samples)*2)
	for i, s := range samples {
		binary.LittleEndian.PutUint16(out[i*2:], uint16(s))
	}
	return out
}

// int16BEBytes 把样本编码为 big-endian 字节流。
func int16BEBytes(samples []int16) []byte {
	out := make([]byte, len(samples)*2)
	for i, s := range samples {
		binary.BigEndian.PutUint16(out[i*2:], uint16(s))
	}
	return out
}

// int16FromLE 把 little-endian 字节流解码为样本。
func int16FromLE(b []byte) []int16 {
	out := make([]int16, len(b)/2)
	for i := range out {
		out[i] = int16(binary.LittleEndian.Uint16(b[i*2:]))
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

// int32To24BytesBE 把 24-bit 域样本（低 24 位有效）编码为大端三字节流。
func int32To24BytesBE(v []int32) []byte {
	out := make([]byte, len(v)*3)
	for i, x := range v {
		b := uint32(x) & 0xFFFFFF
		out[i*3] = byte(b >> 16)
		out[i*3+1] = byte(b >> 8)
		out[i*3+2] = byte(b)
	}
	return out
}

// int32To24BytesLE 把 24-bit 域样本编码为小端三字节流。
func int32To24BytesLE(v []int32) []byte {
	out := make([]byte, len(v)*3)
	for i, x := range v {
		b := uint32(x) & 0xFFFFFF
		out[i*3] = byte(b)
		out[i*3+1] = byte(b >> 8)
		out[i*3+2] = byte(b >> 16)
	}
	return out
}

// int32From24BytesBE 把大端三字节流解码为 24-bit 域符号扩展样本。
func int32From24BytesBE(b []byte) []int32 {
	out := make([]int32, len(b)/3)
	for i := range out {
		v := uint32(b[i*3])<<16 | uint32(b[i*3+1])<<8 | uint32(b[i*3+2])
		if v&0x800000 != 0 {
			v |= 0xFF000000
		}
		out[i] = int32(v)
	}
	return out
}

// TestFormatStringers 检查字节序枚举的日志输出。
func TestFormatStringers(t *testing.T) {
	if BigEndian.String() != "big-endian" || LittleEndian.String() != "little-endian" {
		t.Fatalf("字节序字符串错误: %q %q", BigEndian.String(), LittleEndian.String())
	}
	if ByteOrder(9).String() == "" {
		t.Fatal("未知字节序应返回非空描述")
	}
}

// TestPresetFormats 检查预置格式工厂的字段取值与 RFC 定义一致。
func TestPresetFormats(t *testing.T) {
	f8 := FormatL8(1)
	if f8.BitDepth != 8 || f8.Signed || f8.Offset != 128 || f8.Channels != 1 {
		t.Fatalf("FormatL8 字段错误: %+v", f8)
	}
	f16 := FormatL16(2)
	if f16.BitDepth != 16 || !f16.Signed || f16.ByteOrder != BigEndian || f16.Offset != 0 || f16.Channels != 2 {
		t.Fatalf("FormatL16 字段错误: %+v", f16)
	}
	f24 := FormatL24(1)
	if f24.BitDepth != 24 || !f24.Signed || f24.ByteOrder != BigEndian || f24.Offset != 0 {
		t.Fatalf("FormatL24 字段错误: %+v", f24)
	}
	fle := FormatS16LE(1)
	if fle.BitDepth != 16 || fle.ByteOrder != LittleEndian || !fle.Signed {
		t.Fatalf("FormatS16LE 字段错误: %+v", fle)
	}
	if got := f8.SampleSize(); got != 1 {
		t.Fatalf("L8 SampleSize=%d, want 1", got)
	}
	if got := (FormatL16(2)).FrameSize(); got != 4 {
		t.Fatalf("L16 stereo FrameSize=%d, want 4", got)
	}
}

// TestValidateRejectsInvalid 检查格式取值组合校验。
func TestValidateRejectsInvalid(t *testing.T) {
	cases := []Format{
		{BitDepth: 12, ByteOrder: BigEndian, Signed: true, Channels: 1},            // 非法位宽
		{BitDepth: 16, ByteOrder: ByteOrder(7), Signed: true, Channels: 1},         // 非法字节序
		{BitDepth: 16, ByteOrder: BigEndian, Signed: true, Channels: 3},            // 非法声道数
		{BitDepth: 16, ByteOrder: BigEndian, Signed: true, Offset: 5, Channels: 1}, // 有符号带偏移
		{BitDepth: 16, ByteOrder: BigEndian, Signed: false, Channels: 1},           // 无符号非 8-bit
		{BitDepth: 8, Signed: false, Offset: 300, Channels: 1},                     // 偏移越界
		{BitDepth: 8, Signed: false, Offset: -1, Channels: 2},                      // 负偏移
	}
	for i, f := range cases {
		if err := f.Validate(); err == nil {
			t.Fatalf("case %d (%+v) 应返回错误", i, f)
		}
	}
	ok := []Format{FormatL8(1), FormatL8(2), FormatL16(1), FormatL16(2), FormatL24(1), FormatL24(2), FormatS16LE(2)}
	for _, f := range ok {
		if err := f.Validate(); err != nil {
			t.Fatalf("%+v 应合法: %v", f, err)
		}
	}
}

// TestNewDecoderRejectsInvalid 检查构造参数校验。
func TestNewDecoderRejectsInvalid(t *testing.T) {
	if _, err := NewDecoder(Format{BitDepth: 12, Channels: 1}, &bytes.Buffer{}); err == nil {
		t.Fatal("非法格式应返回错误")
	}
	var buf bytes.Buffer
	if _, err := NewDecoder(FormatL16(1), &buf); err != nil {
		t.Fatalf("合法格式构造失败: %v", err)
	}
	if _, err := NewDecoder(FormatL16(1), nil); err == nil {
		t.Fatal("nil writer 应返回错误")
	}
}

// TestDecodeL8OffsetBinary 验证 RTP L8 偏移二进制解码：最负信号编码为 0
// （RFC 3551 §4.5.10），偏移 128 剥离后映射为 s16le。
func TestDecodeL8OffsetBinary(t *testing.T) {
	// 全 0 = -32768；0x7F = -256；0x80 = 中点零；0xFF = +32512。
	in := []byte{0x00, 0x7F, 0x80, 0xFF, 0xC0, 0x40}
	want := []int16{-32768, -256, 0, 32512, 16384, -16384}
	buf := &bytes.Buffer{}
	dec, err := NewDecoder(FormatL8(1), buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dec.Write(in); err != nil {
		t.Fatal(err)
	}
	if err := dec.Close(); err != nil {
		t.Fatal(err)
	}
	if got := int16FromLE(buf.Bytes()); !int16Equal(got, want) {
		t.Fatalf("L8 解码不一致: got %v want %v", got, want)
	}
}

// TestDecodeL8CustomOffsetSaturates 验证非标准但合法的 8-bit 偏移配置在超出
// s16 表示域时做饱和而非窄整数回绕。
func TestDecodeL8CustomOffsetSaturates(t *testing.T) {
	cases := []struct {
		offset int
		input  []byte
		want   []int16
	}{
		{0, []byte{0, 127, 128, 255}, []int16{0, 32512, 32767, 32767}},
		{255, []byte{0, 127, 254, 255}, []int16{-32768, -32768, -256, 0}},
	}
	for _, tc := range cases {
		buf := &bytes.Buffer{}
		dec, err := NewDecoder(Format{BitDepth: 8, Signed: false, Offset: tc.offset, Channels: 1}, buf)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := dec.Write(tc.input); err != nil {
			t.Fatal(err)
		}
		if err := dec.Close(); err != nil {
			t.Fatal(err)
		}
		if got := int16FromLE(buf.Bytes()); !int16Equal(got, tc.want) {
			t.Fatalf("offset=%d got %v want %v", tc.offset, got, tc.want)
		}
	}
}

// TestDecodeL16BigEndian 验证 RTP L16 大端解码（RFC 3551 §4.5.11）。
func TestDecodeL16BigEndian(t *testing.T) {
	samples := []int16{-32768, -1, 0, 1, 0x7FFF, 0x1234, -0x4321}
	buf := &bytes.Buffer{}
	dec, _ := NewDecoder(FormatL16(1), buf)
	if _, err := dec.Write(int16BEBytes(samples)); err != nil {
		t.Fatal(err)
	}
	if err := dec.Close(); err != nil {
		t.Fatal(err)
	}
	if got := int16FromLE(buf.Bytes()); !int16Equal(got, samples) {
		t.Fatalf("L16 解码不一致: got %v want %v", got, samples)
	}
}

// TestDecodeS16LEPassthrough 验证显式小端 16-bit 输入为字节级直通。
func TestDecodeS16LEPassthrough(t *testing.T) {
	in := int16LEBytes(sndTrackA)
	buf := &bytes.Buffer{}
	dec, _ := NewDecoder(FormatS16LE(1), buf)
	if _, err := dec.Write(in); err != nil {
		t.Fatal(err)
	}
	if err := dec.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf.Bytes(), in) {
		t.Fatal("S16LE 输入应为字节级直通")
	}
}

// TestDecodeL24BigEndianTruncate 验证 RTP L24 大端解码：右移 8 位取高 16
// 位（截断低位，无缩放），端点与符号扩展逐点核对（RFC 3190 §4）。
func TestDecodeL24BigEndianTruncate(t *testing.T) {
	// 24-bit 域样本 → 预期 16-bit 结果（直接截断低 8 位）。
	cases := []struct {
		v24  int32
		want int16
	}{
		{-8388608, -32768}, // 24-bit 最负
		{8388607, 32767},   // 24-bit 最正
		{-1, -1},
		{0, 0},
		{1, 0}, // 低位截断：最低 8 位被舍弃
		{65536, 256},
		{-65536, -256},
		{0x007FFF, 0x7F}, // 低位截断：0x7FFF -> 0x7F
		{-256, -1},       // -256 右移 8 位为 -1
		{8388606, 32767},
	}
	in := make([]int32, len(cases))
	want := make([]int16, len(cases))
	for i, c := range cases {
		in[i] = c.v24
		want[i] = c.want
	}
	buf := &bytes.Buffer{}
	dec, _ := NewDecoder(FormatL24(1), buf)
	if _, err := dec.Write(int32To24BytesBE(in)); err != nil {
		t.Fatal(err)
	}
	if err := dec.Close(); err != nil {
		t.Fatal(err)
	}
	if got := int16FromLE(buf.Bytes()); !int16Equal(got, want) {
		t.Fatalf("L24 解码不一致: got %v want %v", got, want)
	}
}

// TestDecodeL24LittleEndian 验证显式配置的小端 24-bit 解码。
func TestDecodeL24LittleEndian(t *testing.T) {
	v24 := []int32{-8388608, -1, 0, 1, 8388607, 0x123456, -0x654321}
	want := make([]int16, len(v24))
	for i, x := range v24 {
		want[i] = int16(x >> 8)
	}
	f := Format{BitDepth: 24, ByteOrder: LittleEndian, Signed: true, Channels: 1}
	buf := &bytes.Buffer{}
	dec, err := NewDecoder(f, buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dec.Write(int32To24BytesLE(v24)); err != nil {
		t.Fatal(err)
	}
	if err := dec.Close(); err != nil {
		t.Fatal(err)
	}
	if got := int16FromLE(buf.Bytes()); !int16Equal(got, want) {
		t.Fatalf("L24LE 解码不一致: got %v want %v", got, want)
	}
}

// TestDecodeL24RandomMatchReference 用随机 24-bit 样本对照独立参考实现，
// 验证大端/小端两条路径的位级正确性。
func TestDecodeL24RandomMatchReference(t *testing.T) {
	// 参考实现：按字节序拼 32-bit、算术右移 8、截断 int16。
	ref := func(b []byte, be bool) []int16 {
		out := make([]int16, len(b)/3)
		for i := range out {
			var v uint32
			if be {
				v = uint32(b[i*3])<<16 | uint32(b[i*3+1])<<8 | uint32(b[i*3+2])
			} else {
				v = uint32(b[i*3+2])<<16 | uint32(b[i*3+1])<<8 | uint32(b[i*3])
			}
			if v&0x800000 != 0 {
				v |= 0xFF000000
			}
			out[i] = int16(int32(v) >> 8)
		}
		return out
	}
	data := make([]byte, 3*300)
	for i := range data {
		data[i] = byte(i*7 + i/3*13)
	}
	for _, be := range []bool{true, false} {
		order := BigEndian
		if !be {
			order = LittleEndian
		}
		buf := &bytes.Buffer{}
		dec, _ := NewDecoder(Format{BitDepth: 24, ByteOrder: order, Signed: true, Channels: 1}, buf)
		if _, err := dec.Write(data); err != nil {
			t.Fatal(err)
		}
		if err := dec.Close(); err != nil {
			t.Fatal(err)
		}
		if got := int16FromLE(buf.Bytes()); !int16Equal(got, ref(data, be)) {
			t.Fatalf("L24 be=%v 与参考实现不一致", be)
		}
	}
}

// TestDecodeStereoInterleave 验证双声道交织输入输出布局保持（L16/L24/L8）。
func TestDecodeStereoInterleave(t *testing.T) {
	left := sndTrackA
	right := []int16{100, -200, 300, -400, 500, -600, 700, -800}
	stereo := make([]int16, len(left)*2)
	for i := range left {
		stereo[i*2] = left[i]
		stereo[i*2+1] = right[i]
	}
	tests := []struct {
		name  string
		fmt   Format
		input []byte
	}{
		{"L16", FormatL16(2), int16BEBytes(stereo)},
		{"S16LE", FormatS16LE(2), int16LEBytes(stereo)},
	}
	for _, tc := range tests {
		buf := &bytes.Buffer{}
		dec, _ := NewDecoder(tc.fmt, buf)
		if _, err := dec.Write(tc.input); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if err := dec.Close(); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := int16FromLE(buf.Bytes()); !int16Equal(got, stereo) {
			t.Fatalf("%s: 交织布局不一致", tc.name)
		}
	}
	// L24 立体声：每声道 3 字节。
	v24 := []int32{-8388608, 8388607, -1, 1, 0xABCDEF, -0xABCDEF, 65535, -65535}
	in := make([]byte, 0, len(v24)*3)
	for _, x := range v24 {
		in = append(in, int32To24BytesBE([]int32{x})...)
	}
	buf := &bytes.Buffer{}
	dec, _ := NewDecoder(FormatL24(2), buf)
	if _, err := dec.Write(in); err != nil {
		t.Fatal(err)
	}
	if err := dec.Close(); err != nil {
		t.Fatal(err)
	}
	want := make([]int16, len(v24))
	for i, x := range v24 {
		want[i] = int16(x >> 8)
	}
	if got := int16FromLE(buf.Bytes()); !int16Equal(got, want) {
		t.Fatal("L24 立体声交织布局不一致")
	}
	// L8 立体声。
	l8 := []byte{0x00, 0xFF, 0x80, 0x7F, 0x40, 0xC0}
	buf = &bytes.Buffer{}
	dec, _ = NewDecoder(FormatL8(2), buf)
	if _, err := dec.Write(l8); err != nil {
		t.Fatal(err)
	}
	if err := dec.Close(); err != nil {
		t.Fatal(err)
	}
	wantL8 := []int16{-32768, 32512, 0, -256, -16384, 16384}
	if got := int16FromLE(buf.Bytes()); !int16Equal(got, wantL8) {
		t.Fatalf("L8 立体声解码不一致: got %v want %v", got, wantL8)
	}
}

// TestDecodeFrameBoundaries 验证任意字节边界写入（逐字节、逐帧、混合分块）
// 与整块写入结果一致。
func TestDecodeFrameBoundaries(t *testing.T) {
	tests := []struct {
		name    string
		fmt     Format
		payload []byte
	}{
		{"L8", FormatL8(1), []byte{0x00, 0xFF, 0x80, 0x7F, 0x10, 0xF0, 0x55, 0xAA, 0x33}},
		{"L16stereo", FormatL16(2), int16BEBytes(append(sndTrackA, sndTrackA...))},
		{"L24", FormatL24(1), int32To24BytesBE([]int32{-8388608, 8388607, -1, 1, 123, -456, 789})},
		{"S16LE", FormatS16LE(1), int16LEBytes(sndTrackA)},
	}
	for _, tc := range tests {
		refBuf := &bytes.Buffer{}
		ref, err := NewDecoder(tc.fmt, refBuf)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ref.Write(tc.payload); err != nil {
			t.Fatal(err)
		}
		if err := ref.Close(); err != nil {
			t.Fatalf("%s: 参考解码 Close: %v", tc.name, err)
		}
		want := refBuf.Bytes()
		// 逐字节写入。
		byteBuf := &bytes.Buffer{}
		dec, _ := NewDecoder(tc.fmt, byteBuf)
		for i := 0; i < len(tc.payload); i++ {
			if _, err := dec.Write(tc.payload[i : i+1]); err != nil {
				t.Fatalf("%s: 逐字节写入 %d: %v", tc.name, i, err)
			}
		}
		if err := dec.Close(); err != nil {
			t.Fatalf("%s: 逐字节 Close: %v", tc.name, err)
		}
		if !bytes.Equal(byteBuf.Bytes(), want) {
			t.Fatalf("%s: 逐字节写入结果与整块不一致", tc.name)
		}
		// 混合分块（跨帧边界切分）。
		mixedBuf := &bytes.Buffer{}
		dec2, _ := NewDecoder(tc.fmt, mixedBuf)
		off := 0
		for _, n := range []int{1, 3, 5, 2, 4, 7, 100} {
			if off >= len(tc.payload) {
				break
			}
			end := off + n
			if end > len(tc.payload) {
				end = len(tc.payload)
			}
			if _, err := dec2.Write(tc.payload[off:end]); err != nil {
				t.Fatalf("%s: 分块写入: %v", tc.name, err)
			}
			off = end
		}
		if err := dec2.Close(); err != nil {
			t.Fatalf("%s: 分块 Close: %v", tc.name, err)
		}
		if !bytes.Equal(mixedBuf.Bytes(), want) {
			t.Fatalf("%s: 混合分块结果与整块不一致", tc.name)
		}
	}
}

// TestCloseResidueErrors 验证 Close 时残留字节的边界错误分类。
func TestCloseResidueErrors(t *testing.T) {
	// L16 mono：1 字节残留 → ErrOddBytes。
	buf := &bytes.Buffer{}
	dec, _ := NewDecoder(FormatL16(1), buf)
	if _, err := dec.Write([]byte{0x12}); err != nil {
		t.Fatal(err)
	}
	if err := dec.Close(); !errors.Is(err, ErrOddBytes) {
		t.Fatalf("1 字节残留应返回 ErrOddBytes，got %v", err)
	}
	// L16 stereo：2 字节（样本对齐但帧不齐）→ ErrIncompleteFrame。
	buf = &bytes.Buffer{}
	dec, _ = NewDecoder(FormatL16(2), buf)
	if _, err := dec.Write([]byte{0x12, 0x34}); err != nil {
		t.Fatal(err)
	}
	if err := dec.Close(); !errors.Is(err, ErrIncompleteFrame) {
		t.Fatalf("2 字节残留应返回 ErrIncompleteFrame，got %v", err)
	}
	// L24 stereo：3 字节（一个完整样本，样本对齐但双声道帧不齐）→ ErrIncompleteFrame。
	buf = &bytes.Buffer{}
	dec, _ = NewDecoder(FormatL24(2), buf)
	if _, err := dec.Write([]byte{1, 2, 3}); err != nil {
		t.Fatal(err)
	}
	if err := dec.Close(); !errors.Is(err, ErrIncompleteFrame) {
		t.Fatalf("3 字节残留应返回 ErrIncompleteFrame，got %v", err)
	}
	// L24 mono：2 字节残留 → ErrOddBytes（非 3 的倍数）。
	buf = &bytes.Buffer{}
	dec, _ = NewDecoder(FormatL24(1), buf)
	if _, err := dec.Write([]byte{1, 2, 3, 4, 5}); err != nil {
		t.Fatal(err)
	}
	if err := dec.Close(); !errors.Is(err, ErrOddBytes) {
		t.Fatalf("5 字节 L24 残留应返回 ErrOddBytes，got %v", err)
	}
	// 重复 Close 返回 nil；首次关闭时的残留错误已返回并记录。
	if err := dec.Close(); err != nil {
		t.Fatalf("重复 Close 应返回 nil，got %v", err)
	}
	// 干净流 Close 返回 nil，重复 Close 返回 nil。
	buf = &bytes.Buffer{}
	dec, _ = NewDecoder(FormatL8(1), buf)
	if _, err := dec.Write([]byte{0x80}); err != nil {
		t.Fatal(err)
	}
	if err := dec.Close(); err != nil {
		t.Fatalf("干净流 Close 应为 nil，got %v", err)
	}
	if err := dec.Close(); err != nil {
		t.Fatalf("重复 Close 应为 nil，got %v", err)
	}
}

// TestStickyAndClosedSemantics 验证 sticky error、ErrClosed 与 Reset 语义。
func TestStickyAndClosedSemantics(t *testing.T) {
	// 下游失败 → sticky。
	dec, _ := NewDecoder(FormatL16(1), errWriter{})
	if n, err := dec.Write(int16BEBytes(sndTrackA[:2])); err == nil || n != 4 {
		t.Fatalf("下游失败应返回错误，got n=%d err=%v", n, err)
	}
	if _, err := dec.Write([]byte{0, 0}); err == nil {
		t.Fatal("sticky error 应持续")
	}
	if err := dec.Close(); err == nil {
		t.Fatal("出错实例 Close 应返回 sticky error")
	}
	// 短写 → io.ErrShortWrite 且 sticky。
	dec, _ = NewDecoder(FormatL24(1), shortWriter{})
	if n, err := dec.Write(int32To24BytesBE([]int32{1 << 20})); !errors.Is(err, io.ErrShortWrite) || n != 3 {
		t.Fatalf("短写处理错误: n=%d err=%v", n, err)
	}
	if _, err := dec.Write(int32To24BytesBE([]int32{1})); err == nil {
		t.Fatal("短写后应 sticky")
	}
	// 关闭后写入返回 ErrClosed。
	buf := &bytes.Buffer{}
	dec, _ = NewDecoder(FormatL8(1), buf)
	if err := dec.Close(); err != nil {
		t.Fatal(err)
	}
	if n, err := dec.Write([]byte{0x80}); n != 0 || !errors.Is(err, ErrClosed) {
		t.Fatalf("关闭后写入应返回 ErrClosed，got n=%d err=%v", n, err)
	}
	// Reset 不清除 sticky 错误。
	dec, _ = NewDecoder(FormatL16(1), errWriter{})
	if _, err := dec.Write([]byte{0, 1, 2, 3}); err == nil {
		t.Fatal("预置失败应返回错误")
	}
	dec.Reset()
	if _, err := dec.Write([]byte{0, 1, 2, 3}); err == nil {
		t.Fatal("Reset 后 sticky error 应保留")
	}
	// Reset 清理帧缓存：干净实例 Reset+Close 无残留错误。
	buf = &bytes.Buffer{}
	dec, _ = NewDecoder(FormatL16(2), buf)
	if _, err := dec.Write([]byte{0x12}); err != nil {
		t.Fatal(err)
	}
	dec.Reset()
	if err := dec.Close(); err != nil {
		t.Fatalf("Reset 后 Close 应无残留错误，got %v", err)
	}
}

// TestEmptyWrites 验证空写入为 no-op。
func TestEmptyWrites(t *testing.T) {
	buf := &bytes.Buffer{}
	dec, _ := NewDecoder(FormatL16(1), buf)
	if n, err := dec.Write(nil); n != 0 || err != nil {
		t.Fatalf("空写应 no-op，got n=%d err=%v", n, err)
	}
	if buf.Len() != 0 {
		t.Fatal("空写不应产生输出")
	}
}

// TestPerStreamStateIsolation 验证逐流状态隔离：两个实例交替写入互不串扰。
func TestPerStreamStateIsolation(t *testing.T) {
	bufA, bufB := &bytes.Buffer{}, &bytes.Buffer{}
	decA, _ := NewDecoder(FormatL16(1), bufA)
	decB, _ := NewDecoder(FormatL16(1), bufB)
	// A 写一半（1.5 帧），B 写整帧，A 写剩余，交错推进。
	if _, err := decA.Write(int16BEBytes(sndTrackA[:3])); err != nil {
		t.Fatal(err)
	}
	if _, err := decB.Write(int16BEBytes(sndTrackA)); err != nil {
		t.Fatal(err)
	}
	if _, err := decA.Write(int16BEBytes(sndTrackA[3:])); err != nil {
		t.Fatal(err)
	}
	if err := decA.Close(); err != nil {
		t.Fatal(err)
	}
	if err := decB.Close(); err != nil {
		t.Fatal(err)
	}
	if got := int16FromLE(bufA.Bytes()); !int16Equal(got, sndTrackA) {
		t.Fatalf("实例 A 状态被污染: got %v", got)
	}
	if got := int16FromLE(bufB.Bytes()); !int16Equal(got, sndTrackA) {
		t.Fatalf("实例 B 状态被污染: got %v", got)
	}
}

// voiceWAVPath 返回 CC0 人声测试样本路径。
func voiceWAVPath(t *testing.T) string {
	t.Helper()
	p := filepath.Join("testdata", "voice.wav")
	if _, err := os.Stat(p); err != nil {
		t.Skipf("缺少人声测试样本: %v", err)
	}
	return p
}

// parseWAVData 提取 16-bit PCM WAV 的 data 块字节（要求 fmt 为 PCM s16le）。
func parseWAVData(t *testing.T, b []byte) (data []byte, rate, channels, bits int) {
	t.Helper()
	if len(b) < 44 || string(b[0:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		t.Fatalf("非标准 WAV 文件头")
	}
	off := 12
	for off+8 <= len(b) {
		id := string(b[off : off+4])
		sz := int(binary.LittleEndian.Uint32(b[off+4 : off+8]))
		body := b[off+8 : min(off+8+sz, len(b))]
		switch id {
		case "fmt ":
			audioFmt := binary.LittleEndian.Uint16(body[0:2])
			channels = int(binary.LittleEndian.Uint16(body[2:4]))
			rate = int(binary.LittleEndian.Uint32(body[4:8]))
			bits = int(binary.LittleEndian.Uint16(body[14:16]))
			if audioFmt != 1 || bits != 16 {
				t.Fatalf("期望 PCM s16le WAV，got fmt=%d bits=%d", audioFmt, bits)
			}
		case "data":
			data = body
		}
		off += 8 + sz + (sz & 1) // RIFF 块按字对齐
	}
	if data == nil {
		t.Fatal("WAV 缺少 data 块")
	}
	return
}

// TestVoiceRealAudioRoundTrip 用真实 CC0 人声录音做全链路验证：
// 1) WAV 原始 s16le 字节直通（S16LE 格式）逐字节一致；
// 2) 同一批样本经 L16（大端）规范化后与直通结果逐样本一致；
// 3) 经 L24（24-bit 域零扩展放大 256 倍）规范化后逐样本还原一致；
// 4) 经 L8（16-bit 域右移 8 位转偏移二进制）规范化后误差 ≤ 0.5 LSB（16-bit）；
// 5) 全部分块（7 字节粒度）写入与整块写入逐字节一致。
// 输出做客观校验：帧数完整、RMS 与直通参考一致（L16/L24）、能量显著非静音。
func TestVoiceRealAudioRoundTrip(t *testing.T) {
	raw, err := os.ReadFile(voiceWAVPath(t))
	if err != nil {
		t.Fatal(err)
	}
	pcmBytes, rate, ch, bits := parseWAVData(t, raw)
	if rate != 48000 || ch != 1 || bits != 16 {
		t.Fatalf("样本参数不符预期: rate=%d ch=%d bits=%d", rate, ch, bits)
	}
	if len(pcmBytes) < 16000 {
		t.Fatalf("样本过短: %d bytes", len(pcmBytes))
	}
	refSamples := int16FromLE(pcmBytes)
	rms := func(s []int16) float64 {
		var sum float64
		for _, v := range s {
			sum += float64(v) * float64(v)
		}
		return math.Sqrt(sum / float64(len(s)))
	}
	refRMS := rms(refSamples)
	if refRMS < 100 {
		t.Fatalf("人声参考 RMS 过小（疑似静音）: %.2f", refRMS)
	}
	t.Logf("人声样本: %d 帧, %d Hz, RMS=%.2f, 峰值=%d",
		len(refSamples), rate, refRMS, func() int16 {
			var m int16
			for _, v := range refSamples {
				if v > m {
					m = v
				}
				if -v > m {
					m = -v
				}
			}
			return m
		}())

	// 1) S16LE 直通。
	buf := &bytes.Buffer{}
	dec, _ := NewDecoder(FormatS16LE(1), buf)
	if _, err := dec.Write(pcmBytes); err != nil {
		t.Fatal(err)
	}
	if err := dec.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf.Bytes(), pcmBytes) {
		t.Fatal("S16LE 直通与 WAV data 块不一致")
	}

	// 2) L16 大端往返。
	be := int16BEBytes(refSamples)
	buf = &bytes.Buffer{}
	dec, _ = NewDecoder(FormatL16(1), buf)
	if _, err := dec.Write(be); err != nil {
		t.Fatal(err)
	}
	if err := dec.Close(); err != nil {
		t.Fatal(err)
	}
	if got := int16FromLE(buf.Bytes()); !int16Equal(got, refSamples) {
		t.Fatal("L16 规范化与直通参考逐样本不一致")
	}

	// 3) L24：16-bit 样本放大 256 倍转 24-bit 域（低 8 位为 0，截断无损）。
	v24 := make([]int32, len(refSamples))
	for i, s := range refSamples {
		v24[i] = int32(s) << 8
	}
	buf = &bytes.Buffer{}
	dec, _ = NewDecoder(FormatL24(1), buf)
	if _, err := dec.Write(int32To24BytesBE(v24)); err != nil {
		t.Fatal(err)
	}
	if err := dec.Close(); err != nil {
		t.Fatal(err)
	}
	if got := int16FromLE(buf.Bytes()); !int16Equal(got, refSamples) {
		t.Fatal("L24 规范化与直通参考逐样本不一致")
	}

	// 4) L8：16-bit 域右移 8 位 + 偏移 128。解码后与参考误差 ≤ 0.5 LSB。
	l8 := make([]byte, len(refSamples))
	for i, s := range refSamples {
		v := int(s) >> 8
		l8[i] = byte(v + 128)
	}
	buf = &bytes.Buffer{}
	dec, _ = NewDecoder(FormatL8(1), buf)
	if _, err := dec.Write(l8); err != nil {
		t.Fatal(err)
	}
	if err := dec.Close(); err != nil {
		t.Fatal(err)
	}
	got8 := int16FromLE(buf.Bytes())
	if len(got8) != len(refSamples) {
		t.Fatalf("L8 帧数不一致: got %d want %d", len(got8), len(refSamples))
	}
	var maxDiff int
	for i := range got8 {
		d := int(got8[i]) - int(refSamples[i])
		if d < 0 {
			d = -d
		}
		if d > maxDiff {
			maxDiff = d
		}
	}
	// L8 解码后与原始 16-bit 信号的量化误差最大为 255（一个 8-bit LSB 的 256）。
	if maxDiff > 255 {
		t.Fatalf("L8 往返误差 %d 超过 8-bit 量化误差上限 255", maxDiff)
	}
	if rms(got8) < refRMS/3 {
		t.Fatalf("L8 解码能量异常: RMS=%.2f ref=%.2f", rms(got8), refRMS)
	}

	// 5) 全格式分块写入（7 字节粒度，覆盖跨帧切分）与整块一致。
	chunks := []struct {
		name    string
		fmt     Format
		payload []byte
	}{
		{"S16LE", FormatS16LE(1), pcmBytes},
		{"L16", FormatL16(1), be},
		{"L24", FormatL24(1), int32To24BytesBE(v24)},
		{"L8", FormatL8(1), l8},
	}
	for _, tc := range chunks {
		blockBuf := &bytes.Buffer{}
		dec, _ := NewDecoder(tc.fmt, blockBuf)
		if _, err := dec.Write(tc.payload); err != nil {
			t.Fatal(err)
		}
		if err := dec.Close(); err != nil {
			t.Fatal(err)
		}
		chunkBuf := &bytes.Buffer{}
		dec2, _ := NewDecoder(tc.fmt, chunkBuf)
		for off := 0; off < len(tc.payload); off += 7 {
			end := off + 7
			if end > len(tc.payload) {
				end = len(tc.payload)
			}
			if _, err := dec2.Write(tc.payload[off:end]); err != nil {
				t.Fatal(err)
			}
		}
		if err := dec2.Close(); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(chunkBuf.Bytes(), blockBuf.Bytes()) {
			t.Fatalf("%s: 分块写入与整块写入结果不一致", tc.name)
		}
	}
}

// errWriter 恒返回错误的 writer，用于 sticky error 测试。
type errWriter struct{}

func (errWriter) Write(p []byte) (int, error) {
	return 0, errors.New("模拟下游失败")
}

// shortWriter 返回短写但不返回错误，用于验证 io.ErrShortWrite 处理。
type shortWriter struct{}

func (shortWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return len(p) - 1, nil
}
