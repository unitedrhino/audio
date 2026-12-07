// 文件说明：验证 AAC-LC ASC、逐帧编解码、访问单元边界及错误语义。
package aac

import (
	"errors"
	"io"
	"math"
	"testing"

	waxaac "github.com/colespringer/waxflow/codec/aac"
)

// TestFrameRoundTrip 验证任意 PCM 分块经 AAC-LC 编码、ASC 解析和逐帧解码后保持帧时序。
func TestFrameRoundTrip(t *testing.T) {
	const sampleCount = 4097
	encoder, err := NewEncoder(EncoderConfig{SampleRate: 44100, Channels: 1, Bitrate: 64000})
	if err != nil {
		t.Fatal(err)
	}
	asc := encoder.AudioSpecificConfig()
	if len(asc) != 2 {
		t.Fatalf("ASC 长度=%d，期望 2", len(asc))
	}
	stream, err := ParseASC(asc)
	if err != nil {
		t.Fatal(err)
	}
	if stream.SampleRate != 44100 || stream.Channels != 1 || stream.FrameSamples != FrameSamples {
		t.Fatalf("ASC 配置=%+v", stream)
	}

	pcm := testSignal(sampleCount, 1)
	var frames []Frame
	emit := func(frame Frame) error {
		frame.Data = append([]byte(nil), frame.Data...)
		frames = append(frames, frame)
		return nil
	}
	for start := 0; start < len(pcm); {
		end := min(start+733, len(pcm))
		if err := encoder.Encode(pcm[start:end], emit); err != nil {
			t.Fatal(err)
		}
		start = end
	}
	trailer, err := encoder.Finish(emit)
	if err != nil {
		t.Fatal(err)
	}
	if trailer.Samples != sampleCount || trailer.Delay != waxaac.EncoderDelay {
		t.Fatalf("编码尾信息=%+v", trailer)
	}
	if got, want := int64(len(frames)*FrameSamples), trailer.Samples+trailer.Delay+trailer.Padding; got != want {
		t.Fatalf("编码帧覆盖 %d 个样本，尾信息合计 %d", got, want)
	}

	decoder, err := NewDecoder(asc)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]int16, FrameSamples)
	decodedSamples := 0
	nonzero := false
	for i, frame := range frames {
		if frame.PTS != int64(i*FrameSamples) || frame.Samples != FrameSamples || len(frame.Data) == 0 {
			t.Fatalf("第 %d 帧信息异常: pts=%d samples=%d bytes=%d", i, frame.PTS, frame.Samples, len(frame.Data))
		}
		n, err := decoder.Decode(frame.Data, out)
		if err != nil {
			t.Fatalf("解码第 %d 帧: %v", i, err)
		}
		if n != FrameSamples {
			t.Fatalf("解码返回每声道样本数=%d，期望 %d", n, FrameSamples)
		}
		decodedSamples += n
		for _, sample := range out {
			nonzero = nonzero || sample != 0
		}
	}
	if decodedSamples != len(frames)*FrameSamples || !nonzero {
		t.Fatalf("解码样本数=%d，帧数=%d，非静音=%t", decodedSamples, len(frames), nonzero)
	}
	decoder.Close()
	if _, err := decoder.Decode(frames[0].Data, out); !errors.Is(err, ErrClosed) {
		t.Fatalf("关闭后解码错误=%v，期望 ErrClosed", err)
	}
	if err := encoder.Encode(pcm[:1], emit); !errors.Is(err, ErrClosed) {
		t.Fatalf("完成后编码错误=%v，期望 ErrClosed", err)
	}
}

// TestRejectsUnsupportedASCAndInput 验证 HE-AAC 与非法交织 PCM 被明确拒绝，且可恢复的输入错误不污染编码器。
func TestRejectsUnsupportedASCAndInput(t *testing.T) {
	heASC, err := waxaac.BuildHEASC(22050, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseASC(heASC); !errors.Is(err, ErrUnsupportedProfile) {
		t.Fatalf("HE-AAC ASC 错误=%v，期望 ErrUnsupportedProfile", err)
	}
	if _, err := ParseASC(nil); err == nil {
		t.Fatal("空 ASC 未返回错误")
	}
	if _, err := NewEncoder(EncoderConfig{SampleRate: 44100, Channels: 3}); err == nil {
		t.Fatal("三声道编码器未返回错误")
	}
	if _, err := NewEncoder(EncoderConfig{SampleRate: 44100, Channels: 1, Bitrate: -1}); err == nil {
		t.Fatal("负码率编码器未返回错误")
	}

	encoder, err := NewEncoder(EncoderConfig{SampleRate: 48000, Channels: 2})
	if err != nil {
		t.Fatal(err)
	}
	emit := func(Frame) error { return nil }
	if err := encoder.Encode([]int16{1}, emit); !errors.Is(err, ErrInvalidPCM) {
		t.Fatalf("未对齐 PCM 错误=%v，期望 ErrInvalidPCM", err)
	}
	if err := encoder.Encode(make([]int16, FrameSamples*2), emit); err != nil {
		t.Fatalf("未对齐输入后编码有效 PCM: %v", err)
	}
	if _, err := encoder.Finish(emit); err != nil {
		t.Fatal(err)
	}
}

// TestDecoderBufferAndEmptyFrameErrors 验证输出缓冲不足和空 access unit 不消耗解码状态。
func TestDecoderBufferAndEmptyFrameErrors(t *testing.T) {
	encoder, err := NewEncoder(EncoderConfig{SampleRate: 44100, Channels: 1})
	if err != nil {
		t.Fatal(err)
	}
	asc := encoder.AudioSpecificConfig()
	var frame Frame
	emit := func(value Frame) error {
		frame = value
		frame.Data = append([]byte(nil), value.Data...)
		return nil
	}
	if err := encoder.Encode(testSignal(FrameSamples*2, 1), emit); err != nil {
		t.Fatal(err)
	}
	if _, err := encoder.Finish(emit); err != nil {
		t.Fatal(err)
	}
	if len(frame.Data) == 0 {
		t.Fatal("编码器未产出帧")
	}
	decoder, err := NewDecoder(asc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decoder.Decode(frame.Data, make([]int16, FrameSamples-1)); !errors.Is(err, io.ErrShortBuffer) {
		t.Fatalf("短缓冲错误=%v，期望 io.ErrShortBuffer", err)
	}
	if _, err := decoder.Decode(nil, make([]int16, FrameSamples)); !errors.Is(err, ErrEmptyAccessUnit) {
		t.Fatalf("空 access unit 错误=%v，期望 ErrEmptyAccessUnit", err)
	}
	if _, err := decoder.Decode(frame.Data, make([]int16, FrameSamples)); err != nil {
		t.Fatalf("可恢复输入错误后解码失败: %v", err)
	}
}

// testSignal 生成幅度受限的正弦 PCM，供编码器测试验证非静音路径。
func testSignal(samples, channels int) []int16 {
	out := make([]int16, samples*channels)
	for i := 0; i < samples; i++ {
		v := int16(math.Round(math.Sin(2*math.Pi*440*float64(i)/44100) * 10000))
		for ch := 0; ch < channels; ch++ {
			out[i*channels+ch] = v
		}
	}
	return out
}
