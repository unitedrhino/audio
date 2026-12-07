// decoder_test.go 验证 G.722 RTP 时钟与 PCM 采样率、流式状态、错误语义，
// 并将真实 CC0 人声样本的解码结果与 FFmpeg 参考输出逐字节交叉比对。
package g722

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"testing"
)

// TestClockRatesAndPayloadExpansion 固化 G.722 的 8 kHz RTP 时钟与 16 kHz PCM
// 输出差异，以及每个 64 kbit/s 码字字节产生两个单声道样本的映射。
func TestClockRatesAndPayloadExpansion(t *testing.T) {
	if BitRate != 64000 || RTPClockRate != 8000 || SampleRate != 16000 || Channels != 1 {
		t.Fatalf("G.722 时钟参数错误：码率=%d RTP=%d PCM=%d 声道=%d", BitRate, RTPClockRate, SampleRate, Channels)
	}
	var output bytes.Buffer
	decoder, err := NewDecoder(&output)
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte{0xA5}, 160)
	if n, err := decoder.Write(payload); err != nil || n != len(payload) {
		t.Fatalf("解码写入失败：n=%d err=%v", n, err)
	}
	if err := decoder.Close(); err != nil {
		t.Fatal(err)
	}
	if got, want := output.Len(), len(payload)*4; got != want {
		t.Fatalf("16 kHz PCM 字节数=%d，期望 %d（320 样本）", got, want)
	}
}

// TestDecodeAgainstFFmpegCC0VoiceReference 验证 CC0 真人语音经 FFmpeg 编为
// G.722 后，本解码器与 FFmpeg 独立解码参考 PCM 一致；测试不要求运行 FFmpeg。
func TestDecodeAgainstFFmpegCC0VoiceReference(t *testing.T) {
	payload, err := os.ReadFile("testdata/voice_cc0.g722")
	if err != nil {
		t.Fatal(err)
	}
	reference, err := os.ReadFile("testdata/voice_ffmpeg_ref.pcm")
	if err != nil {
		t.Fatal(err)
	}
	if len(payload) == 0 || len(reference) != len(payload)*4 {
		t.Fatalf("参考 fixture 长度无效：G.722=%d PCM=%d", len(payload), len(reference))
	}

	peak := int16(0)
	energy := float64(0)
	for i := 0; i < len(reference); i += 2 {
		sample := int16(binary.LittleEndian.Uint16(reference[i:]))
		if abs16(sample) > abs16(peak) {
			peak = sample
		}
		energy += float64(sample) * float64(sample)
	}
	if abs16(peak) < 500 || energy == 0 {
		t.Fatalf("FFmpeg 参考音频意外接近静音：peak=%d energy=%.0f", peak, energy)
	}

	for _, chunkSize := range []int{len(payload), 1, 79, 160, 509} {
		got := decodeChunks(t, payload, chunkSize)
		if !bytes.Equal(got, reference) {
			for i := range min(len(got), len(reference)) {
				if got[i] != reference[i] {
					t.Fatalf("chunk=%d：PCM 在字节 %d 首次与 FFmpeg 参考不一致，got=%d want=%d", chunkSize, i, got[i], reference[i])
				}
			}
			t.Fatalf("chunk=%d：PCM 长度与 FFmpeg 参考不同，got=%d want=%d", chunkSize, len(got), len(reference))
		}
	}
}

// TestResetRestartsPredictor 验证 Close 后 Reset 清除自适应预测器与 QMF 历史，
// 让重连后的相同负载得到与全新解码器一致的 PCM。
func TestResetRestartsPredictor(t *testing.T) {
	payload, err := os.ReadFile("testdata/voice_cc0.g722")
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	decoder, err := NewDecoder(&output)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decoder.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := decoder.Close(); err != nil {
		t.Fatal(err)
	}
	first := append([]byte(nil), output.Bytes()...)

	output.Reset()
	if err := decoder.Reset(); err != nil {
		t.Fatal(err)
	}
	if _, err := decoder.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := decoder.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(output.Bytes(), first) {
		t.Fatal("Reset 后解码结果与新流首段不一致")
	}
}

// TestWriteErrorsAreSticky 验证下游写入错误与短写均成为 sticky error，且 Reset
// 不会清除可能已部分输出后的流错误。
func TestWriteErrorsAreSticky(t *testing.T) {
	underlying := errors.New("下游写入失败")
	decoder, err := NewDecoder(writerFunc(func([]byte) (int, error) { return 0, underlying }))
	if err != nil {
		t.Fatal(err)
	}
	if n, err := decoder.Write([]byte{0x5A}); n != 1 || !errors.Is(err, underlying) {
		t.Fatalf("下游错误未传播：n=%d err=%v", n, err)
	}
	firstErr := decoder.err
	if _, err := decoder.Write([]byte{0xA5}); err != firstErr {
		t.Fatalf("后续写入未返回同一个 sticky error：got=%v want=%v", err, firstErr)
	}
	if err := decoder.Reset(); err != firstErr {
		t.Fatalf("Reset 不应清除 sticky error：%v", err)
	}
	if err := decoder.Close(); err != firstErr {
		t.Fatalf("首次 Close 应暴露 sticky error：%v", err)
	}
	if err := decoder.Close(); err != nil {
		t.Fatalf("重复 Close 应成功：%v", err)
	}
	if _, err := decoder.Write([]byte{0}); !errors.Is(err, ErrClosed) {
		t.Fatalf("关闭后写入应返回 ErrClosed：%v", err)
	}

	short, err := NewDecoder(writerFunc(func(p []byte) (int, error) { return len(p) - 1, nil }))
	if err != nil {
		t.Fatal(err)
	}
	if n, err := short.Write([]byte{0x01}); n != 1 || !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("短写未转换为 io.ErrShortWrite：n=%d err=%v", n, err)
	}
}

// TestEmptyWriteAndNilWriter 验证空负载为 no-op，且构造时拒绝 nil writer。
func TestEmptyWriteAndNilWriter(t *testing.T) {
	if _, err := NewDecoder(nil); err == nil {
		t.Fatal("nil writer 必须返回错误")
	}
	var output bytes.Buffer
	decoder, err := NewDecoder(&output)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := decoder.Write(nil); n != 0 || err != nil {
		t.Fatalf("空负载写入应为 no-op：n=%d err=%v", n, err)
	}
	if output.Len() != 0 {
		t.Fatal("空负载不应产生 PCM")
	}
}

// decodeChunks 用单一解码器按固定大小分块解码，模拟连续 RTP 负载进入同一流。
func decodeChunks(t *testing.T, payload []byte, chunkSize int) []byte {
	t.Helper()
	var output bytes.Buffer
	decoder, err := NewDecoder(&output)
	if err != nil {
		t.Fatal(err)
	}
	for offset := 0; offset < len(payload); offset += chunkSize {
		end := min(offset+chunkSize, len(payload))
		if n, err := decoder.Write(payload[offset:end]); err != nil || n != end-offset {
			t.Fatalf("chunk=%d offset=%d：写入失败 n=%d err=%v", chunkSize, offset, n, err)
		}
	}
	if err := decoder.Close(); err != nil {
		t.Fatal(err)
	}
	return append([]byte(nil), output.Bytes()...)
}

// abs16 返回 int16 样本的绝对值。
func abs16(value int16) int16 {
	if value == math.MinInt16 {
		return math.MaxInt16
	}
	if value < 0 {
		return -value
	}
	return value
}

// writerFunc 将函数适配为 io.Writer，供下游失败和短写测试使用。
type writerFunc func([]byte) (int, error)

// Write 调用底层测试函数模拟 io.Writer 行为。
func (f writerFunc) Write(p []byte) (int, error) {
	return f(p)
}
