// decoder_test.go 验证 G.726 32 kbit/s 解码器的时钟参数、RTP/AAL2 位序、
// 流式状态、错误语义，并用真实 CC0 人声样本与 FFmpeg 独立解码参考做信噪比
// 交叉比较；官方 G.191 数字序列的离线核验记录见 testdata/README.txt。
package g726

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"testing"
)

// TestClockRatesAndPayloadExpansion 固化 G726-32 的 8 kHz RTP 时钟、8 kHz
// PCM 输出与每字节两个码字的负载展开关系（20 ms 帧负载 80 字节）。
func TestClockRatesAndPayloadExpansion(t *testing.T) {
	if BitRate != 32000 || RTPClockRate != 8000 || SampleRate != 8000 || Channels != 1 || PayloadBytesPer20ms != 80 {
		t.Fatalf("G.726 32 kbps 参数错误：码率=%d RTP=%d PCM=%d 声道=%d 20ms字节=%d",
			BitRate, RTPClockRate, SampleRate, Channels, PayloadBytesPer20ms)
	}
	var output bytes.Buffer
	decoder, err := NewDecoder(PackingRTP, &output)
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte{0x08}, PayloadBytesPer20ms)
	if n, err := decoder.Write(payload); err != nil || n != len(payload) {
		t.Fatalf("解码写入失败：n=%d err=%v", n, err)
	}
	if err := decoder.Close(); err != nil {
		t.Fatal(err)
	}
	if got, want := output.Len(), len(payload)*4; got != want {
		t.Fatalf("PCM 字节数=%d，期望 %d（160 样本）", got, want)
	}
}

// TestDecodeAgainstFFmpegCC0VoiceReference 验证 CC0 真人语音经 FFmpeg 编为
// G726-32（RTP 位序）与 AAL2 位序后，本解码器两种方向的输出与 FFmpeg 的
// 独立解码参考保持至少 30 dB SNR，且整帧与多分块解码逐字节一致；测试不
// 要求运行 FFmpeg。
func TestDecodeAgainstFFmpegCC0VoiceReference(t *testing.T) {
	for _, tc := range []struct {
		name      string
		packing   Packing
		stream    string
		reference string
	}{
		{name: "rtp", packing: PackingRTP, stream: "voice_cc0_rtp.g726", reference: "voice_rtp_ref.pcm"},
		{name: "aal2", packing: PackingAAL2, stream: "voice_cc0_aal2.g726", reference: "voice_aal2_ref.pcm"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload, err := os.ReadFile("testdata/" + tc.stream)
			if err != nil {
				t.Fatal(err)
			}
			reference, err := os.ReadFile("testdata/" + tc.reference)
			if err != nil {
				t.Fatal(err)
			}
			if len(payload) == 0 || len(reference) != len(payload)*4 {
				t.Fatalf("参考 fixture 长度无效：G.726=%d PCM=%d", len(payload), len(reference))
			}
			if tc.packing == PackingAAL2 {
				rtp, err := os.ReadFile("testdata/voice_cc0_rtp.g726")
				if err != nil {
					t.Fatal(err)
				}
				for i := range payload {
					wantByte := (rtp[i] >> 4) | ((rtp[i] & 0x0F) << 4)
					if payload[i] != wantByte {
						t.Fatalf("AAL2 夹具第 %d 字节不是 RTP 夹具的 nibble 交换", i)
					}
				}
			}

			baseline := []byte(nil)
			for _, chunkSize := range []int{len(payload), 1, 2, 80, 508} {
				got := decodeChunks(t, tc.packing, payload, chunkSize)
				if baseline == nil {
					baseline = got
				} else if !bytes.Equal(got, baseline) {
					t.Fatalf("chunk=%d：分块解码未保持流状态", chunkSize)
				}
			}
			if got := pcmSNR(baseline, reference); got < 30 {
				t.Fatalf("真人语音与 FFmpeg 参考 SNR=%.2f dB，低于 30 dB", got)
			}
		})
	}
}

// pcmSNR 计算同长度 s16le 样本流的信噪比；参考静音或无样本时返回 0。
func pcmSNR(got, reference []byte) float64 {
	if len(got) == 0 || len(got) != len(reference) || len(got)%2 != 0 {
		return 0
	}
	var signalEnergy, errorEnergy float64
	for i := 0; i < len(got); i += 2 {
		want := int16(binary.LittleEndian.Uint16(reference[i:]))
		diff := int(int16(binary.LittleEndian.Uint16(got[i:]))) - int(want)
		signalEnergy += float64(want) * float64(want)
		errorEnergy += float64(diff) * float64(diff)
	}
	if signalEnergy == 0 {
		return 0
	}
	if errorEnergy == 0 {
		return math.Inf(1)
	}
	return 10 * math.Log10(signalEnergy/errorEnergy)
}

// TestSingleBytePayloadIsValid 验证 RTP 负载单字节包含两个完整码字，不因
// 字节数为奇数而误拒绝。
func TestSingleBytePayloadIsValid(t *testing.T) {
	var output bytes.Buffer
	decoder, err := NewDecoder(PackingRTP, &output)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := decoder.Write([]byte{0x81}); n != 1 || err != nil {
		t.Fatalf("单字节 RTP 负载应解码为两个样本：n=%d err=%v", n, err)
	}
	if got, want := output.Len(), 4; got != want {
		t.Fatalf("单字节负载输出 %d 字节，期望 %d", got, want)
	}
}

// TestDownstreamErrorsAreSticky 验证下游写入错误与短写均成为 sticky error，
// Reset 不清除，Close 暴露该错误，关闭后写入返回 ErrClosed。
func TestDownstreamErrorsAreSticky(t *testing.T) {
	underlying := errors.New("下游写入失败")
	decoder, err := NewDecoder(PackingRTP, writerFunc(func([]byte) (int, error) { return 0, underlying }))
	if err != nil {
		t.Fatal(err)
	}
	if n, err := decoder.Write([]byte{0x5A, 0xA5}); n != 2 || !errors.Is(err, underlying) {
		t.Fatalf("下游错误未传播：n=%d err=%v", n, err)
	}
	firstErr := decoder.err
	if _, err := decoder.Write([]byte{0x5A, 0xA5}); err != firstErr {
		t.Fatalf("后续写入未返回同一个 sticky error：got=%v want=%v", err, firstErr)
	}
	if err := decoder.Reset(); err != firstErr {
		t.Fatalf("Reset 不应清除 sticky error：%v", err)
	}
	if err := decoder.Close(); err != firstErr {
		t.Fatalf("首次 Close 应暴露 sticky error：%v", err)
	}
	if err := decoder.Reset(); err != firstErr {
		t.Fatalf("关闭后 Reset 不应清除 sticky error：%v", err)
	}
	if err := decoder.Close(); err != nil {
		t.Fatalf("重复 Close 应成功：%v", err)
	}
	if _, err := decoder.Write(nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("关闭后写入应返回 ErrClosed：%v", err)
	}

	short, err := NewDecoder(PackingRTP, writerFunc(func(p []byte) (int, error) { return len(p) - 1, nil }))
	if err != nil {
		t.Fatal(err)
	}
	if n, err := short.Write([]byte{0x01, 0x02}); n != 2 || !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("短写未转换为 io.ErrShortWrite：n=%d err=%v", n, err)
	}
}

// TestEmptyWriteAndInvalidConstruction 验证空负载为 no-op，nil writer 与
// 未知打包方向在构造期报错。
func TestEmptyWriteAndInvalidConstruction(t *testing.T) {
	if _, err := NewDecoder(PackingRTP, nil); err == nil {
		t.Fatal("nil writer 必须返回错误")
	}
	if _, err := NewDecoder(Packing(7), io.Discard); err == nil {
		t.Fatal("未知打包方向必须返回错误")
	}
	var output bytes.Buffer
	decoder, err := NewDecoder(PackingAAL2, &output)
	if err != nil {
		t.Fatal(err)
	}
	if decoder.Packing() != PackingAAL2 {
		t.Fatalf("Packing()=%v，期望 aal2", decoder.Packing())
	}
	if n, err := decoder.Write(nil); n != 0 || err != nil {
		t.Fatalf("空负载写入应为 no-op：n=%d err=%v", n, err)
	}
	if output.Len() != 0 {
		t.Fatal("空负载不应产生 PCM")
	}
}

// TestResetRestartsPredictor 验证 Reset 清空自适应状态：Reset 后重写同一
// 负载，输出恰为新流首段与旧段的拼接（即状态真正归零），而非重复整段。
func TestResetRestartsPredictor(t *testing.T) {
	payload := []byte{0x55, 0xAA, 0x11, 0x88, 0xC3, 0x3C}
	var first bytes.Buffer
	fresh, err := NewDecoder(PackingRTP, &first)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fresh.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := fresh.Close(); err != nil {
		t.Fatal(err)
	}

	var output bytes.Buffer
	decoder, err := NewDecoder(PackingRTP, &output)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decoder.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := decoder.Reset(); err != nil {
		t.Fatal(err)
	}
	if _, err := decoder.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := decoder.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(output.Bytes(), first.Bytes()) {
		t.Fatal("Reset 后重解码前缀与新流首段不一致")
	}
	if got, want := output.Len(), first.Len()*2; got != want {
		t.Fatalf("Reset 后总输出 %d 字节，期望首段两倍 %d", got, want)
	}
}

// TestResetAfterClose 验证关闭正常人声流后可重置并以相同参数开始新流。
func TestResetAfterClose(t *testing.T) {
	for _, tc := range []struct {
		packing Packing
		fixture string
	}{
		{PackingRTP, "testdata/voice_cc0_rtp.g726"},
		{PackingAAL2, "testdata/voice_cc0_aal2.g726"},
	} {
		packing := tc.packing
		payload, err := os.ReadFile(tc.fixture)
		if err != nil {
			t.Fatal(err)
		}
		if len(payload) == 0 {
			t.Fatalf("人声夹具为空：%s", tc.fixture)
		}
		var output bytes.Buffer
		decoder, err := NewDecoder(packing, &output)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := decoder.Write(payload); err != nil {
			t.Fatal(err)
		}
		first := append([]byte(nil), output.Bytes()...)
		if err := decoder.Close(); err != nil {
			t.Fatal(err)
		}
		if err := decoder.Reset(); err != nil {
			t.Fatal(err)
		}
		if _, err := decoder.Write(payload); err != nil {
			t.Fatalf("packing=%v: 关闭后重置无法写入: %v", packing, err)
		}
		if !bytes.Equal(output.Bytes()[len(first):], first) {
			t.Fatalf("packing=%v: 关闭后重置的输出与新流不一致", packing)
		}
	}
}

// decodeChunks 用单一解码器按固定大小分块解码，模拟连续 RTP 负载进入同一流。
func decodeChunks(t *testing.T, packing Packing, payload []byte, chunkSize int) []byte {
	t.Helper()
	if chunkSize <= 0 {
		t.Fatalf("chunkSize 必须为正数，got=%d", chunkSize)
	}
	var output bytes.Buffer
	decoder, err := NewDecoder(packing, &output)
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

// writerFunc 将函数适配为 io.Writer，供下游失败和短写测试使用。
type writerFunc func([]byte) (int, error)

// Write 调用底层测试函数模拟 io.Writer 行为。
func (f writerFunc) Write(p []byte) (int, error) {
	return f(p)
}
