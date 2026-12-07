// g711_test.go 覆盖 G.711 流式编解码：与 mediacommon 查表的逐样本交叉验证、
// 任意帧边界（含奇数字节残帧）、错误输入、sticky error 与关闭语义。
package g711

import (
	"bytes"
	"errors"
	"io"
	"math/rand"
	"testing"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/g711"
)

// encodeRef 用 mediacommon 原生 API 生成参考编码（big-endian 输入），
// 与本包封装做交叉验证。
func encodeRef(law Law, pcm []int16) []byte {
	be := make([]byte, len(pcm)*2)
	for i, s := range pcm {
		be[i*2] = byte(uint16(s) >> 8)
		be[i*2+1] = byte(s)
	}
	var (
		out []byte
		err error
	)
	switch law {
	case Alaw:
		out, err = g711.Alaw(be).Marshal()
	case Mulaw:
		out, err = g711.Mulaw(be).Marshal()
	}
	if err != nil {
		panic(err)
	}
	return out
}

// decodeRef 用 mediacommon 原生 API 生成参考解码（big-endian 输出）。
func decodeRef(law Law, payload []byte) []int16 {
	var be []byte
	switch law {
	case Alaw:
		var out g711.Alaw
		out.Unmarshal(payload)
		be = out
	case Mulaw:
		var out g711.Mulaw
		out.Unmarshal(payload)
		be = out
	}
	out := make([]int16, len(be)/2)
	for i := range out {
		out[i] = int16(uint16(be[i*2])<<8 | uint16(be[i*2+1]))
	}
	return out
}

// TestLawString 检查律型日志输出。
func TestLawString(t *testing.T) {
	if Alaw.String() != "alaw" || Mulaw.String() != "mulaw" {
		t.Fatalf("律型字符串错误: %q %q", Alaw.String(), Mulaw.String())
	}
	if Law(9).String() == "" {
		t.Fatal("未知律型应返回非空描述")
	}
}

// TestNewRejectsInvalidParams 检查构造参数校验。
func TestNewRejectsInvalidParams(t *testing.T) {
	var buf bytes.Buffer
	for _, law := range []Law{Law(-1), Law(2)} {
		if _, err := NewDecoder(law, &buf); err == nil {
			t.Fatalf("law=%d 应返回错误", int(law))
		}
		if _, err := NewEncoder(law, &buf); err == nil {
			t.Fatalf("law=%d 应返回错误", int(law))
		}
	}
	if _, err := NewDecoder(Alaw, nil); err == nil {
		t.Fatal("nil writer 应返回错误")
	}
	if _, err := NewEncoder(Mulaw, nil); err == nil {
		t.Fatal("nil writer 应返回错误")
	}
}

// TestDecodeRoundTripMatchesMediacommon 验证编码→解码往返与 mediacommon
// 直查表逐样本一致，覆盖全部 int16 端点与随机样本。
func TestDecodeRoundTripMatchesMediacommon(t *testing.T) {
	for _, law := range []Law{Alaw, Mulaw} {
		samples := []int16{-32768, -32767, -1, 0, 1, 127, 128, 255, 256, 32766, 32767}
		rng := rand.New(rand.NewSource(1))
		for i := 0; i < 512; i++ {
			samples = append(samples, int16(rng.Intn(65536)-32768))
		}
		encBuf := &bytes.Buffer{}
		enc, err := NewEncoder(law, encBuf)
		if err != nil {
			t.Fatalf("%v: 创建编码器失败: %v", law, err)
		}
		if _, err := enc.Write(int16LEBytes(samples)); err != nil {
			t.Fatalf("%v: 编码失败: %v", law, err)
		}
		if err := enc.Close(); err != nil {
			t.Fatalf("%v: 关闭编码器失败: %v", law, err)
		}
		if got, want := encBuf.Bytes(), encodeRef(law, samples); !bytes.Equal(got, want) {
			t.Fatalf("%v: 编码结果与 mediacommon 不一致: got %d bytes, want %d bytes", law, len(got), len(want))
		}

		decBuf := &bytes.Buffer{}
		dec, err := NewDecoder(law, decBuf)
		if err != nil {
			t.Fatalf("%v: 创建解码器失败: %v", law, err)
		}
		if _, err := dec.Write(encBuf.Bytes()); err != nil {
			t.Fatalf("%v: 解码失败: %v", law, err)
		}
		if err := dec.Close(); err != nil {
			t.Fatalf("%v: 关闭解码器失败: %v", law, err)
		}
		if got, want := int16FromLE(decBuf.Bytes()), decodeRef(law, encBuf.Bytes()); !int16Equal(got, want) {
			t.Fatalf("%v: 解码结果与 mediacommon 不一致: got %d samples, want %d samples", law, len(got), len(want))
		}
	}
}

// TestDecodeFrameBoundaries 验证任意字节边界写入（含逐字节与奇数总长）与
// 整块写入结果一致；G.711 每字节一个样本，任意长度均合法。
func TestDecodeFrameBoundaries(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	payload := make([]byte, 257) // 奇数长度
	rng.Read(payload)
	want := decodeRef(Alaw, payload)

	splits := [][]int{{257}, {256, 1}, {1, 256}, {128, 1, 128}, {1, 1, 255},
		{2, 255}, {7, 100, 150}}
	for _, split := range splits {
		buf := &bytes.Buffer{}
		dec, err := NewDecoder(Alaw, buf)
		if err != nil {
			t.Fatal(err)
		}
		rest := payload
		for _, n := range split {
			chunk := rest[:n]
			rest = rest[n:]
			if _, err := dec.Write(chunk); err != nil {
				t.Fatalf("split %v: 写入失败: %v", split, err)
			}
		}
		if err := dec.Close(); err != nil {
			t.Fatalf("split %v: 关闭失败: %v", split, err)
		}
		if got := int16FromLE(buf.Bytes()); !int16Equal(got, want) {
			t.Fatalf("split %v: 结果与整块解码不一致", split)
		}
	}
}

// TestEncodeOddBytesStickyError 验证编码器对奇数字节输入的 sticky error。
func TestEncodeOddBytesStickyError(t *testing.T) {
	buf := &bytes.Buffer{}
	enc, _ := NewEncoder(Mulaw, buf)
	if n, err := enc.Write([]byte{1, 2, 3}); err == nil || n != 0 {
		t.Fatalf("奇数字节应报错且不消耗，got n=%d err=%v", n, err)
	}
	if _, err := enc.Write([]byte{1, 2}); !errors.Is(err, ErrOddBytes) {
		t.Fatal("错误后应保持 sticky")
	}
	if err := enc.Close(); err != nil {
		t.Fatalf("关闭应成功清场，got %v", err)
	}
	if _, err := enc.Write([]byte{1, 2}); !errors.Is(err, ErrClosed) {
		t.Fatal("关闭后写入应返回 ErrClosed")
	}
	if err := enc.Close(); err != nil {
		t.Fatal("重复 Close 应返回 nil")
	}
}

// TestDecoderStickyDownstreamError 验证下游 writer 失败后的 sticky 行为。
func TestDecoderStickyDownstreamError(t *testing.T) {
	dec, _ := NewDecoder(Alaw, errWriter{})
	payload := encodeRef(Alaw, []int16{100, -100, 200})
	if _, err := dec.Write(payload); err == nil {
		t.Fatal("下游失败应返回错误")
	}
	if _, err := dec.Write(payload); err == nil {
		t.Fatal("sticky error 应持续")
	}
}

// TestEncoderStickyDownstreamError 验证编码器下游失败的 sticky 行为。
func TestEncoderStickyDownstreamError(t *testing.T) {
	enc, _ := NewEncoder(Alaw, errWriter{})
	if _, err := enc.Write(int16LEBytes([]int16{1, 2, 3})); err == nil {
		t.Fatal("下游失败应返回错误")
	}
	if _, err := enc.Write(int16LEBytes([]int16{4})); err == nil {
		t.Fatal("sticky error 应持续")
	}
}

// TestShortWriteFailures 验证下游违反 io.Writer 契约返回短写且无错误时，本包
// 将其转换为 io.ErrShortWrite 并保持 sticky 错误。
func TestShortWriteFailures(t *testing.T) {
	dec, _ := NewDecoder(Alaw, shortWriter{})
	if n, err := dec.Write([]byte{0xD5}); !errors.Is(err, io.ErrShortWrite) || n != 1 {
		t.Fatalf("解码短写处理错误: n=%d err=%v", n, err)
	}

	enc, _ := NewEncoder(Mulaw, shortWriter{})
	if n, err := enc.Write(int16LEBytes([]int16{1234})); !errors.Is(err, io.ErrShortWrite) || n != 2 {
		t.Fatalf("编码短写处理错误: n=%d err=%v", n, err)
	}
}

// TestEmptyWrites 验证空写入为 no-op。
func TestEmptyWrites(t *testing.T) {
	buf := &bytes.Buffer{}
	dec, _ := NewDecoder(Alaw, buf)
	enc, _ := NewEncoder(Mulaw, buf)
	if n, err := dec.Write(nil); n != 0 || err != nil {
		t.Fatalf("空写解码应 no-op，got n=%d err=%v", n, err)
	}
	if n, err := enc.Write(nil); n != 0 || err != nil {
		t.Fatalf("空写编码应 no-op，got n=%d err=%v", n, err)
	}
	if buf.Len() != 0 {
		t.Fatal("空写不应产生输出")
	}
}

// TestStreamInterface 验证 Decoder/Encoder 满足 io.Writer，可直接接入
// io.Copy 等流式管道。
func TestStreamInterface(t *testing.T) {
	var _ ioWriter = (*Decoder)(nil)
	var _ ioWriter = (*Encoder)(nil)
}

// ioWriter 仅用于编译期断言，避免直接引入 io 包别名歧义。
type ioWriter interface {
	Write(p []byte) (int, error)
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

// int16LEBytes 把样本编码为 little-endian 字节流。
func int16LEBytes(samples []int16) []byte {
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
