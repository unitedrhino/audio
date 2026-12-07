// 文件说明：验证 G.711 输出扩展（PCMA↔PCMU 律转换与 PCM/G.722/G.726/LATM/AAC
// 输入）的分块流式、PTS/Flush/Reset、立体声下混与 CC0 真实音频行为。
package transcode

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"testing"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
	"github.com/unitedrhino/audio/aac"
	"github.com/unitedrhino/audio/g711"
	"github.com/unitedrhino/audio/g722"
	"github.com/unitedrhino/audio/g726"
	"github.com/unitedrhino/audio/pcm"
)

// TestPCMAToPCMULawConversion 验证 PCMA↔PCMU 任意分块输入的 20ms 分帧、
// PTS 推进与目标律回解非静音。
func TestPCMAToPCMULawConversion(t *testing.T) {
	for _, test := range []struct {
		name  string
		input Codec
	}{
		{name: "PCMA→PCMU", input: CodecPCMA},
		{name: "PCMU→PCMA", input: CodecPCMU},
	} {
		t.Run(test.name, func(t *testing.T) {
			stream, err := New(Config{Input: test.input, Output: oppositeLaw(test.input)})
			if err != nil {
				t.Fatal(err)
			}
			payload := encodeG711(t, test.input, voiceSamples(400, G711SampleRate))
			var frames []Frame
			// 任意字节分块：首段 79 字节 + 第二段 81 字节 + 剩余整块。
			first, err := stream.Push(payload[:79], 3*time.Second)
			if err != nil || len(first) != 0 {
				t.Fatalf("首段分块: frames=%d err=%v", len(first), err)
			}
			frames = append(frames, first...)
			secondPTS := 3*time.Second + samplesDuration(79, G711SampleRate)
			second, err := stream.Push(payload[79:160], secondPTS)
			if err != nil {
				t.Fatal(err)
			}
			frames = append(frames, second...)
			third, err := stream.Push(payload[160:], 3*time.Second+20*time.Millisecond)
			if err != nil {
				t.Fatal(err)
			}
			frames = append(frames, third...)
			tail, err := stream.Flush()
			if err != nil {
				t.Fatal(err)
			}
			frames = append(frames, tail...)
			// 重采样器存在约 8ms 固有延迟并在 Flush 冲出尾部样本：400 输入
			// 样本重采样后约 400±1 样本，可能落在 2 或 3 个 20ms 帧内。
			if len(frames) < 2 || len(frames) > 3 {
				t.Fatalf("输出帧数=%d，期望 2~3", len(frames))
			}
			totalValid := 0
			for i, frame := range frames {
				wantPTS := 3*time.Second + time.Duration(i)*FrameDuration
				if frame.Codec != oppositeLaw(test.input) || frame.SampleRate != G711SampleRate || len(frame.Payload) != g711SamplesPerFrame {
					t.Fatalf("第 %d 帧格式错误: codec=%s rate=%d bytes=%d", i, frame.Codec, frame.SampleRate, len(frame.Payload))
				}
				if frame.PTS != wantPTS || frame.SamplesPerChannel != g711SamplesPerFrame {
					t.Fatalf("第 %d 帧时钟错误: PTS=%s samples=%d", i, frame.PTS, frame.SamplesPerChannel)
				}
				if !frame.ValidSamplesKnown {
					t.Fatalf("第 %d 帧有效样本应视为已知", i)
				}
				totalValid += frame.ValidSamplesPerChannel
			}
			if totalValid < 395 || totalValid > 405 {
				t.Fatalf("有效样本合计=%d，期望约 400", totalValid)
			}
			if energy(decodeG711(t, oppositeLaw(test.input), frames[0].Payload)) == 0 {
				t.Fatal("律转换输出意外全静音")
			}
		})
	}
}

// TestLPCMToG711StreamingChunks 验证立体声 L16 输入任意分块转 PCMA 的
// 下混、20ms 分帧与 PTS 推进。
func TestLPCMToG711StreamingChunks(t *testing.T) {
	stream, err := New(Config{Input: CodecPCM, Output: CodecPCMA, InputSampleRate: 16000, PCMFormat: pcm.FormatL16(2)})
	if err != nil {
		t.Fatal(err)
	}
	mono := voiceSamples(1600, 16000)
	stereo := make([]byte, len(mono)*4)
	for i, sample := range mono {
		// 左声道全幅、右声道半幅，供下混后能量可检测。
		value := uint16(sample)
		stereo[i*4] = byte(value >> 8)
		stereo[i*4+1] = byte(value)
		half := uint16(sample / 2)
		stereo[i*4+2] = byte(half >> 8)
		stereo[i*4+3] = byte(half)
	}
	var frames []Frame
	// 按交织采样帧的整数倍不规则切块（1/7/101/283/8 帧，共 1600 帧覆盖
	// 全部输入）；RTP 打包按完整采样帧，PCM 输入不接受跨采样帧切片。
	prev := 0
	for _, chunkFrames := range []int{1, 7, 101, 283, 8, 400, 400, 400} {
		end := min(prev+chunkFrames*4, len(stereo))
		pts := 2*time.Second + samplesDuration(int64(prev/4), 16000)
		got, err := stream.Push(stereo[prev:end], pts)
		if err != nil {
			t.Fatalf("Push(%d): %v", end, err)
		}
		frames = append(frames, got...)
		prev = end
		if prev >= len(stereo) {
			break
		}
	}
	if prev != len(stereo) {
		t.Fatalf("分块未覆盖全部输入: %d/%d", prev, len(stereo))
	}
	tail, err := stream.Flush()
	if err != nil {
		t.Fatal(err)
	}
	frames = append(frames, tail...)
	// 1600 样本 @16kHz → 约 800±1 样本 @8kHz → 5~6 个 20ms 帧。
	if len(frames) < 5 || len(frames) > 6 {
		t.Fatalf("输出帧数=%d，期望 5~6", len(frames))
	}
	totalEnergy := uint64(0)
	for i, frame := range frames {
		if frame.Codec != CodecPCMA || frame.SampleRate != G711SampleRate || len(frame.Payload) != g711SamplesPerFrame {
			t.Fatalf("第 %d 帧格式错误: %+v", i, frame)
		}
		wantPTS := 2*time.Second + time.Duration(i)*FrameDuration
		if frame.PTS != wantPTS {
			t.Fatalf("第 %d 帧 PTS=%s，期望 %s", i, frame.PTS, wantPTS)
		}
		totalEnergy += energy(decodeG711(t, CodecPCMA, frame.Payload))
	}
	if totalEnergy == 0 {
		t.Fatal("立体声下混输出意外全静音")
	}
}

// TestG722ToG711FrameBoundaries 验证 G.722 每字节 8kHz tick 计时与 PCMA
// 输出帧边界、ExpectedInputPTS 推进。
func TestG722ToG711FrameBoundaries(t *testing.T) {
	stream, err := New(Config{Input: CodecG722, Output: CodecPCMA})
	if err != nil {
		t.Fatal(err)
	}
	payload := make([]byte, 480) // 480 RTP tick = 60ms
	var frames []Frame
	for offset := 0; offset < len(payload); offset += 97 {
		end := min(offset+97, len(payload))
		pts := samplesDuration(int64(offset), g722.RTPClockRate)
		got, err := stream.Push(payload[offset:end], pts)
		if err != nil {
			t.Fatalf("Push(%d): %v", offset, err)
		}
		frames = append(frames, got...)
	}
	wantNext := samplesDuration(int64(len(payload)), g722.RTPClockRate)
	if got, ok := stream.ExpectedInputPTS(); !ok || got != wantNext {
		t.Fatalf("ExpectedInputPTS=(%s,%t)，期望 (%s,true)", got, ok, wantNext)
	}
	tail, err := stream.Flush()
	if err != nil {
		t.Fatal(err)
	}
	frames = append(frames, tail...)
	// G.722 每字节解码出 2 个 16kHz 样本：480 字节 → 960 样本 @16kHz，
	// 重采样到 8kHz 恰为 480 样本 = 3 个完整 20ms 帧。
	if len(frames) != 3 {
		t.Fatalf("输出帧数=%d，期望 3", len(frames))
	}
	for i, frame := range frames {
		if frame.Codec != CodecPCMA || len(frame.Payload) != g711SamplesPerFrame {
			t.Fatalf("第 %d 帧格式错误: %+v", i, frame)
		}
		if frame.PTS != time.Duration(i)*FrameDuration {
			t.Fatalf("第 %d 帧 PTS=%s", i, frame.PTS)
		}
		if frame.ValidSamplesPerChannel != g711SamplesPerFrame {
			t.Fatalf("第 %d 帧有效样本=%d，期望 160", i, frame.ValidSamplesPerChannel)
		}
	}
	// 有效样本合计必须等于重采样输出总量（480 样本 @8kHz 时钟）。
	totalValid := 0
	for _, frame := range frames {
		totalValid += frame.ValidSamplesPerChannel
	}
	if totalValid != 480 {
		t.Fatalf("有效样本合计=%d，期望 480", totalValid)
	}
}

// TestG726ToPCMUFlushTailAndReset 验证 G.726 RTP 输入转 PCMU 的尾帧静音
// 补齐、ValidSamplesPerChannel 保留与 Reset 后新流 PTS 基准。
func TestG726ToPCMUFlushTailAndReset(t *testing.T) {
	stream, err := New(Config{Input: CodecG726, Output: CodecPCMU})
	if err != nil {
		t.Fatal(err)
	}
	// 80 字节 → 160 样本（整帧）+ 41 字节 → 82 样本（尾帧需补齐）。
	first, err := stream.Push(make([]byte, 80), 250*time.Millisecond)
	if err != nil || len(first) != 1 {
		t.Fatalf("整帧 Push: frames=%d err=%v", len(first), err)
	}
	if first[0].PTS != 250*time.Millisecond || first[0].ValidSamplesPerChannel != g711SamplesPerFrame {
		t.Fatalf("整帧输出错误: %+v", first[0])
	}
	secondPTS := 250*time.Millisecond + samplesDuration(160, G711SampleRate)
	second, err := stream.Push(make([]byte, 41), secondPTS)
	if err != nil || len(second) != 0 {
		t.Fatalf("尾帧 Push: frames=%d err=%v", len(second), err)
	}
	tail, err := stream.Flush()
	if err != nil {
		t.Fatal(err)
	}
	if len(tail) != 1 {
		t.Fatalf("尾帧 Flush 帧数=%d，期望 1", len(tail))
	}
	if tail[0].PTS != 250*time.Millisecond+20*time.Millisecond {
		t.Fatalf("尾帧 PTS=%s", tail[0].PTS)
	}
	if tail[0].ValidSamplesPerChannel != 82 {
		t.Fatalf("尾帧有效样本=%d，期望 82", tail[0].ValidSamplesPerChannel)
	}
	if !tail[0].ValidSamplesKnown {
		t.Fatal("G726 输入有效样本应视为已知")
	}
	owned := append([]byte(nil), tail[0].Payload...)
	if _, err := stream.Push(make([]byte, 2), 3*time.Second); !errors.Is(err, ErrClosed) {
		t.Fatalf("Flush 后 Push 应返回 ErrClosed，got %v", err)
	}
	if err := stream.Reset(); err != nil {
		t.Fatal(err)
	}
	again, err := stream.Push(make([]byte, 80), 9*time.Second)
	if err != nil || len(again) != 1 {
		t.Fatalf("Reset 后 Push: frames=%d err=%v", len(again), err)
	}
	if again[0].PTS != 9*time.Second {
		t.Fatalf("Reset 后 PTS=%s，期望 9s（G711 输出无编码器延迟）", again[0].PTS)
	}
	if !bytes.Equal(tail[0].Payload, owned) {
		t.Fatal("先前返回的 Payload 被后续转换改写")
	}
}

// TestAACToG711Frames 验证 AAC access unit 输入转 PCMA 的 20ms 分帧与
// PTS 沿解码时间线推进。
func TestAACToG711Frames(t *testing.T) {
	units := encodeAACUnits(t, 48000, 3)[:3]
	asc := encodeTestASC(t, 48000)
	stream, err := New(Config{Input: CodecAAC, Output: CodecPCMA, ASC: asc})
	if err != nil {
		t.Fatal(err)
	}
	var frames []Frame
	for i, unit := range units {
		got, err := stream.Push(unit, time.Duration(i)*samplesDuration(AACFrameSamples, 48000))
		if err != nil {
			t.Fatalf("Push(%d): %v", i, err)
		}
		frames = append(frames, got...)
	}
	tail, err := stream.Flush()
	if err != nil {
		t.Fatal(err)
	}
	frames = append(frames, tail...)
	// 3072 输入样本 → 512 重采样样本 → 3 个完整帧 + 尾帧补齐。
	if len(frames) != 4 {
		t.Fatalf("输出帧数=%d，期望 4", len(frames))
	}
	totalValid := 0
	for i, frame := range frames {
		if frame.Codec != CodecPCMA || frame.SampleRate != G711SampleRate || len(frame.Payload) != g711SamplesPerFrame {
			t.Fatalf("第 %d 帧格式错误: %+v", i, frame)
		}
		if frame.PTS != time.Duration(i)*FrameDuration {
			t.Fatalf("第 %d 帧 PTS=%s", i, frame.PTS)
		}
		totalValid += frame.ValidSamplesPerChannel
	}
	if totalValid != 512 {
		t.Fatalf("有效样本合计=%d，期望 512", totalValid)
	}
	if energy(decodeG711(t, CodecPCMA, frames[0].Payload)) == 0 {
		t.Fatal("AAC→PCMA 输出意外全静音")
	}
}

// TestCC0VoiceToG711Decodable 验证 CC0 真实语音（G.722 / G.726-32 RTP / LATM）
// 转 PCMA/PCMU 后可用包内解码器回解出非静音样本。
func TestCC0VoiceToG711Decodable(t *testing.T) {
	t.Run("G722→PCMA", func(t *testing.T) {
		payload, err := os.ReadFile("../g722/testdata/voice_cc0.g722")
		if err != nil {
			t.Fatal(err)
		}
		payload = payload[:min(len(payload), 4000)]
		payload = payload[:len(payload)/160*160]
		stream, err := New(Config{Input: CodecG722, Output: CodecPCMA})
		if err != nil {
			t.Fatal(err)
		}
		frames := pushPCMTestFrames(t, stream, payload, 1, g722.RTPClockRate, time.Second)
		tail, err := stream.Flush()
		if err != nil {
			t.Fatal(err)
		}
		frames = append(frames, tail...)
		total := uint64(0)
		for _, frame := range frames {
			if len(frame.Payload) != g711SamplesPerFrame {
				t.Fatalf("帧长错误: %d", len(frame.Payload))
			}
			total += energy(decodeG711(t, CodecPCMA, frame.Payload))
		}
		if total == 0 {
			t.Fatal("CC0 G.722→PCMA 回解为静音")
		}
	})
	t.Run("G726RTP→PCMU", func(t *testing.T) {
		payload, err := os.ReadFile("../g726/testdata/voice_cc0_rtp.g726")
		if err != nil {
			t.Fatal(err)
		}
		stream, err := New(Config{Input: CodecG726, Output: CodecPCMU})
		if err != nil {
			t.Fatal(err)
		}
		var frames []Frame
		for offset := 0; offset < len(payload); offset += 80 {
			end := min(offset+80, len(payload))
			pts := 2*time.Second + samplesDuration(int64(offset*2), g726.RTPClockRate)
			got, pushErr := stream.Push(payload[offset:end], pts)
			if pushErr != nil {
				t.Fatalf("G726 Push(%d): %v", offset, pushErr)
			}
			frames = append(frames, got...)
		}
		tail, err := stream.Flush()
		if err != nil {
			t.Fatal(err)
		}
		frames = append(frames, tail...)
		total := uint64(0)
		for _, frame := range frames {
			total += energy(decodeG711(t, CodecPCMU, frame.Payload))
		}
		if total == 0 {
			t.Fatal("CC0 G.726→PCMU 回解为静音")
		}
	})
	t.Run("LATM→PCMA", func(t *testing.T) {
		loas, err := os.ReadFile("../latm/testdata/reference.loas")
		if err != nil {
			t.Fatal(err)
		}
		var reference mpeg4audio.AudioSyncStream
		if err := reference.Unmarshal(loas); err != nil {
			t.Fatalf("解析 CC0 LATM 参考流失败: %v", err)
		}
		asc := encodeTestASC(t, 44100)
		stream, err := New(Config{Input: CodecLATM, Output: CodecPCMA, ASC: asc})
		if err != nil {
			t.Fatal(err)
		}
		var frames []Frame
		for index, element := range reference.AudioMuxElements[:20] {
			pts := samplesDuration(int64(index*AACFrameSamples), 44100)
			got, pushErr := stream.Push(element, pts)
			if pushErr != nil {
				t.Fatalf("LATM AU %d: %v", index, pushErr)
			}
			frames = append(frames, got...)
		}
		tail, err := stream.Flush()
		if err != nil {
			t.Fatal(err)
		}
		frames = append(frames, tail...)
		total := uint64(0)
		for _, frame := range frames {
			total += energy(decodeG711(t, CodecPCMA, frame.Payload))
		}
		if total == 0 {
			t.Fatal("CC0 LATM→PCMA 回解为静音")
		}
	})
}

// TestG711InputForcedMonoWithOpusChannels2 固化 G.711 输入固定单声道的约束：
// 显式 OpusChannels=2 不得让 G.711 解码按双声道拆帧（曾致 160 样本只解出 80）。
func TestG711InputForcedMonoWithOpusChannels2(t *testing.T) {
	t.Run("PCMA→PCMU", func(t *testing.T) {
		stream, err := New(Config{Input: CodecPCMA, Output: CodecPCMU, OpusChannels: 2})
		if err != nil {
			t.Fatal(err)
		}
		if stream.inputChannels() != 1 || stream.outChannels != 1 {
			t.Fatalf("G711 律转换声道数错误: in=%d out=%d", stream.inputChannels(), stream.outChannels)
		}
		payload := encodeG711(t, CodecPCMA, voiceSamples(160, G711SampleRate))
		frames, err := stream.Push(payload, 0)
		if err != nil {
			t.Fatal(err)
		}
		tail, err := stream.Flush()
		if err != nil {
			t.Fatal(err)
		}
		frames = append(frames, tail...)
		if len(frames) < 1 || len(frames) > 2 {
			t.Fatalf("输出帧数=%d，期望 1~2", len(frames))
		}
		total := 0
		for _, frame := range frames {
			total += frame.ValidSamplesPerChannel
		}
		if total != 160 {
			t.Fatalf("有效样本合计=%d，期望 160（单声道解码）", total)
		}
	})
	t.Run("PCMU→PCMA", func(t *testing.T) {
		stream, err := New(Config{Input: CodecPCMU, Output: CodecPCMA, OpusChannels: 2})
		if err != nil {
			t.Fatal(err)
		}
		if stream.inputChannels() != 1 || stream.outChannels != 1 {
			t.Fatalf("G711 律转换声道数错误: in=%d out=%d", stream.inputChannels(), stream.outChannels)
		}
		payload := encodeG711(t, CodecPCMU, voiceSamples(160, G711SampleRate))
		frames, err := stream.Push(payload, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		tail, err := stream.Flush()
		if err != nil {
			t.Fatal(err)
		}
		frames = append(frames, tail...)
		total := 0
		for _, frame := range frames {
			total += frame.ValidSamplesPerChannel
		}
		if total != 160 {
			t.Fatalf("有效样本合计=%d，期望 160（单声道解码）", total)
		}
	})
	t.Run("PCMA→AAC", func(t *testing.T) {
		stream, err := New(Config{Input: CodecPCMA, Output: CodecAAC, AACSampleRate: 8000, OpusChannels: 2})
		if err != nil {
			t.Fatal(err)
		}
		if stream.inputChannels() != 1 {
			t.Fatalf("G711→AAC 输入声道=%d，期望 1", stream.inputChannels())
		}
		payload := encodeG711(t, CodecPCMA, voiceSamples(8000, G711SampleRate))
		frames, err := stream.Push(payload, 0)
		if err != nil {
			t.Fatal(err)
		}
		tail, err := stream.Flush()
		if err != nil {
			t.Fatal(err)
		}
		frames = append(frames, tail...)
		total := 0
		for _, frame := range frames {
			total += frame.ValidSamplesPerChannel
		}
		// 8000 输入样本 @8kHz 单声道 → 约 8000 输出样本 @8kHz（同率直通）。
		if total < 7950 || total > 8050 {
			t.Fatalf("有效样本合计=%d，期望约 8000", total)
		}
	})
}

// TestPCMAToG711ShortStreamFlush 验证短于一个输出帧的 LPCM 输入在 Flush
// 时以静音补齐且 PTS 与采样时钟一致。
func TestPCMAToG711ShortStreamFlush(t *testing.T) {
	stream, err := New(Config{Input: CodecPCM, Output: CodecPCMU, InputSampleRate: 8000, PCMFormat: pcm.FormatL16(1)})
	if err != nil {
		t.Fatal(err)
	}
	payload := pcmTestPayload(pcm.FormatL16(1), voiceSamples(40, 8000))
	frames, err := stream.Push(payload, 5*time.Second)
	if err != nil || len(frames) != 0 {
		t.Fatalf("短流不应提前出帧: frames=%d err=%v", len(frames), err)
	}
	tail, err := stream.Flush()
	if err != nil {
		t.Fatal(err)
	}
	if len(tail) != 1 {
		t.Fatalf("尾帧数=%d，期望 1", len(tail))
	}
	if tail[0].PTS != 5*time.Second || tail[0].ValidSamplesPerChannel != 40 || tail[0].SamplesPerChannel != g711SamplesPerFrame {
		t.Fatalf("尾帧错误: %+v", tail[0])
	}
}

// oppositeLaw 返回相反的 G.711 律编码。
func oppositeLaw(codec Codec) Codec {
	if codec == CodecPCMA {
		return CodecPCMU
	}
	return CodecPCMA
}

// ===== CC0 真实语音与独立参考对照 =====
//
// 本节把"真实语音 + 独立离线参考、有效时长与相关性（而非仅非静音）"
// 固化为可复验测试，覆盖全部新 G.711 输出方向 × 两种目标律。不调用
// FFmpeg 或任何外部进程（无 exec），全部参考来自仓库已入库素材：
//
//   - 律转换方向：g722/testdata/voice_cc0.wav（48kHz CC0 语音）降采样
//     到 8kHz 的线性波形——素材本身即独立参考，与被测律转换无关。
//   - G722 方向：g722/testdata/voice_ffmpeg_ref.pcm（FFmpeg 7.1.5 离线
//     解码 voice_cc0.g722 的 16kHz PCM，入库；生成命令与许可见该包
//     testdata/README.txt），降采样到 8kHz 后对照。
//   - G726 方向：g726/testdata/voice_rtp_ref.pcm（FFmpeg 离线解码
//     voice_cc0_rtp.g726 的 8kHz PCM，入库；来源见该包 testdata/README.txt）。
//   - L16/AAC/LATM 方向：pcm/testdata/voice.wav（48kHz CC0 语音）与
//     latm/testdata/reference.wav（44.1kHz CC0 语音，来源与 SHA-256 见
//     latm/doc.go）的原始线性波形。这两类输入经 48k/44.1k→8k 重采样，
//     整段波形相位随采样率比值精度累积，因此按 20ms 帧做短时互相关
//     （帧内去直流 NCC，帧起点允许 ±2 样本搜索），累计统计通过率与
//     帧级 NCC 下限，而非整段单 NCC。
//
// 全部输入按小块（97/320 字节）分块推送并 Flush，覆盖流式路径。
// AAC 方向输入由 share aac.Encoder 现场编码：编码器正确性由 aac 包自身
// 测试负责，本测试用它构造"给定线性波形对应的 AAC 流"以覆盖被测的
// AAC 解码+律转+重采样链；对齐滞后为编码器 1024 样本 priming 换算到
// 8kHz 的 ≈171 样本（share encoder 行为，断言于帧对齐搜索窗口）。

// g711TestVoiceSamples 从 WAV 文件读取单声道 16-bit PCM（跳过标准 44 字节头）。
func g711TestVoiceSamples(t *testing.T, path string) []int16 {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) < 46 || data[12] != 'f' || data[13] != 'm' || data[14] != 't' {
		t.Fatalf("%s 不是标准 WAV", path)
	}
	body := data[44:]
	samples := make([]int16, len(body)/2)
	for i := range samples {
		samples[i] = int16(binary.LittleEndian.Uint16(body[i*2:]))
	}
	return samples
}

// g711ReferenceResample 是独立于被测 resample 包的参考降采样器：标准
// 窗口 sinc（64-tap 汉宁窗，截止 0.5×min(in,out)）在输出网格上对输入
// 线性网格插值，float64 实现，统一处理整数与非整数采样率比。它与被测
// 128-tap Hamming sinc 流式实现分属不同算法族，仅用于构造离线参考；
// 不得用被测实现输出作为参考。初版最近邻抽取在高频语音段产生混叠、
// 分支版 sinc 核存在公式错误，均产生过假阴性；当前实现曾与 FFmpeg
// 离线解码参考对照验证（48k→8k 整段 NCC≈0.99，见 .temp 报告），运行
// 时不依赖 FFmpeg。
func g711ReferenceResample(samples []int16, from, to int) []int16 {
	if from == to {
		return samples
	}
	const taps = 64
	half := taps / 2
	fc := 0.5 * math.Min(float64(from), float64(to)) / float64(from)
	h := make([]float64, taps)
	for i := 0; i < taps; i++ {
		k := i - half
		if k == 0 {
			h[i] = 2 * fc
		} else {
			h[i] = math.Sin(2*math.Pi*fc*float64(k)) / (math.Pi * float64(k))
		}
		w := 0.5 * (1 + math.Cos(math.Pi*float64(i)/float64(taps-1)))
		h[i] *= w
	}
	sum := 0.0
	for _, v := range h {
		sum += v
	}
	for i := range h {
		h[i] /= sum
	}
	// 输出索引与参考网格严格对齐：窗口未进入输入范围的头部输出补零
	//（虚拟零填充，与被测流式实现的首段行为一致），尾部越界即停止。
	// 跳过头部输出会使后续样本索引整体错位，帧级对照全错。
	outCount := int(float64(len(samples)) * float64(to) / float64(from))
	out := make([]int16, 0, outCount)
	for n := 0; n < outCount; n++ {
		t := float64(n) * float64(from) / float64(to)
		center := int(math.Floor(t))
		if center-half+taps > len(samples) {
			break
		}
		acc := 0.0
		for i := 0; i < taps; i++ {
			idx := center - half + i
			if idx < 0 {
				continue // 虚拟零填充：负索引贡献 0
			}
			acc += h[i] * float64(samples[idx])
		}
		v := int(math.Round(acc))
		if v > 32767 {
			v = 32767
		} else if v < -32768 {
			v = -32768
		}
		out = append(out, int16(v))
	}
	return out
}

// g711DecodeLawPayload 用指定律把 G.711 payload 解回线性 PCM。
func g711DecodeLawPayload(t *testing.T, law g711.Law, payload []byte) []int16 {
	t.Helper()
	var out bytes.Buffer
	decoder, err := g711.NewDecoder(law, &out)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decoder.Write(payload); err != nil {
		t.Fatal(err)
	}
	samples := make([]int16, out.Len()/2)
	for i := range samples {
		samples[i] = int16(binary.LittleEndian.Uint16(out.Bytes()[i*2:]))
	}
	return samples
}

// g711PushChunked 按 chunkSize 字节分块推送并 Flush，返回全部输出帧。
func g711PushChunked(t *testing.T, stream *Stream, payload []byte, chunkSize, samplesPerByte, clock int, origin time.Duration) []Frame {
	t.Helper()
	var frames []Frame
	consumed := 0
	for offset := 0; offset < len(payload); offset += chunkSize {
		end := min(offset+chunkSize, len(payload))
		got, err := stream.Push(payload[offset:end], origin+samplesDuration(int64(consumed), clock))
		if err != nil {
			t.Fatalf("Push(%d): %v", offset, err)
		}
		frames = append(frames, got...)
		consumed += (end - offset) * samplesPerByte
	}
	tail, err := stream.Flush()
	if err != nil {
		t.Fatal(err)
	}
	return append(frames, tail...)
}

// g711NCC 计算两段信号去除均值后的归一化互相关（按较短一侧截断）。
func g711NCC(a, b []int16) float64 {
	n := min(len(a), len(b))
	if n < 2 {
		return 0
	}
	a, b = a[:n], b[:n]
	var ma, mb float64
	for i := 0; i < n; i++ {
		ma += float64(a[i])
		mb += float64(b[i])
	}
	ma /= float64(n)
	mb /= float64(n)
	var num, da, db float64
	for i := 0; i < n; i++ {
		x := float64(a[i]) - ma
		y := float64(b[i]) - mb
		num += x * y
		da += x * x
		db += y * y
	}
	if da == 0 || db == 0 {
		return 0
	}
	return num / math.Sqrt(da*db)
}

// g711CollectLinear 汇总输出帧 payload 并按指定律解回线性 PCM，同时返回
// 有效样本合计。
func g711CollectLinear(t *testing.T, law g711.Law, frames []Frame) ([]int16, int) {
	t.Helper()
	var payload []byte
	valid := 0
	for _, frame := range frames {
		payload = append(payload, frame.Payload...)
		valid += frame.ValidSamplesPerChannel
	}
	return g711DecodeLawPayload(t, law, payload), valid
}

// g711BestLagNCC 在 ±maxLag 滞后范围内搜索 out 相对 ref 的最优对齐，
// 返回 NCC 与滞后。
func g711BestLagNCC(out, ref []int16, maxLag int) (float64, int) {
	best, bestLag := -1.0, 0
	for lag := -maxLag; lag <= maxLag; lag++ {
		var a, b []int16
		if lag >= 0 {
			a, b = out[lag:], ref
		} else {
			a, b = out, ref[-lag:]
		}
		if min(len(a), len(b)) < 1000 {
			continue
		}
		if c := g711NCC(a, b); c > best {
			best, bestLag = c, lag
		}
	}
	return best, bestLag
}

// g711FrameAgreementParams 是帧级短时互相关的参数：frameSamples 为
// 比较帧长（20ms@8kHz），search 为每帧起点对齐搜索半径，minFrameNCC
// 为单帧 NCC 下限，maxBadFrames 为整段允许的不达标帧数上限。
type g711FrameAgreementParams struct {
	frameSamples int
	search       int
	minFrameNCC  float64
	maxBadFrames int
	// minBadFrameNCC 是不达标帧仍须满足的 NCC 下限：输出在分歧帧也必须
	// 与参考保持正相关，排除噪声级损坏。
	minBadFrameNCC float64
}

// g711FrameAgreement 把 output 相对 reference 的每 20ms 帧做带起点搜索
// 的短时互相关，返回达标帧数、不达标帧数与最低帧 NCC。帧起点独立对
// 避免长段重采样的相位累积差异影响结论；参考帧静音段（RMS 过低）跳过。
func g711FrameAgreement(output, reference []int16, p g711FrameAgreementParams) (good, bad int, minNCC float64) {
	minNCC = 1
	for start := 0; start+p.frameSamples <= len(reference); start += p.frameSamples {
		refFrame := reference[start : start+p.frameSamples]
		if g711RMS(refFrame) < 200 {
			continue // 静音帧无相关性意义
		}
		best := -1.0
		for lag := -p.search; lag <= p.search; lag++ {
			lo := start + lag
			if lo < 0 || lo+p.frameSamples > len(output) {
				continue
			}
			if c := g711NCC(output[lo:lo+p.frameSamples], refFrame); c > best {
				best = c
			}
		}
		if best >= p.minFrameNCC {
			good++
		} else {
			bad++
			if best < minNCC {
				minNCC = best
			}
		}
	}
	return good, bad, minNCC
}

// g711RMS 返回样本块均方根。
func g711RMS(samples []int16) float64 {
	if len(samples) == 0 {
		return 0
	}
	var total float64
	for _, v := range samples {
		total += float64(v) * float64(v)
	}
	return math.Sqrt(total / float64(len(samples)))
}

// lawToCodec 把 G.711 律映射回输出编码枚举。
func lawToCodec(t *testing.T, law g711.Law) Codec {
	t.Helper()
	switch law {
	case g711.Alaw:
		return CodecPCMA
	case g711.Mulaw:
		return CodecPCMU
	default:
		t.Fatalf("非法律 %d", int(law))
		return 0
	}
}

// TestCC0G711OutputIndependentReference 覆盖全部新 G.711 输出方向 × 两种
// 目标律：真实 CC0 语音经 share 转码 API（小块分块 + Flush）后，与仓库
// 入库的独立离线参考（原始线性波形或 FFmpeg 离线解码 PCM）做相关性
// 对照并断言有效时长黄金值。不调用 FFmpeg 或任何外部进程。
func TestCC0G711OutputIndependentReference(t *testing.T) {
	const (
		// cc0Voice8kSamples 是 g722/g726 人声素材（voice_cc0.wav
		// 0.845333s）对应的 8kHz 样本数。
		cc0Voice8kSamples = 6764
		// pcmVoice8kSamples 是 pcm/testdata/voice.wav（1.341333s @48kHz）
		// 降采样到 8kHz 的样本数。
		pcmVoice8kSamples = 10731
		// latmVoice8kSamples 是 reference.loas（109 个 AAC 帧 @44.1kHz，
		// 2.531s）解码降采样到 8kHz 的有效样本数；前轮 FFmpeg 独立对照
		// 同为 20248。
		latmVoice8kSamples = 20248
	)

	// frameParams 是跨采样率方向的帧级对照参数：20ms 帧、±2 样本起点
	// 搜索、单帧 NCC≥0.90、不达标帧≤6。不达标帧集中于高频擦音弱信号段
	// （其内容本质 >4kHz，任何合法抗混叠低通都会重写；FFmpeg 参考曲线
	// 在这些帧与原始波形同样不相关），但坏帧仍须保持正相关（≥0.45）。
	frameParams := g711FrameAgreementParams{frameSamples: 160, search: 2, minFrameNCC: 0.90, maxBadFrames: 6, minBadFrameNCC: 0.45}

	t.Run("PCMA→PCMU", func(t *testing.T) {
		wav := g711TestVoiceSamples(t, "../g722/testdata/voice_cc0.wav")
		mono8k := g711ReferenceResample(wav, 48000, 8000)
		src := encodeG711(t, CodecPCMA, mono8k)
		stream, err := New(Config{Input: CodecPCMA, Output: CodecPCMU})
		if err != nil {
			t.Fatal(err)
		}
		frames := g711PushChunked(t, stream, src, 97, 1, G711SampleRate, time.Second)
		linear, valid := g711CollectLinear(t, g711.Mulaw, frames)
		if diff := valid - len(mono8k); diff < -4 || diff > 4 {
			t.Fatalf("有效样本=%d，期望≈%d（差 %d）", valid, len(mono8k), diff)
		}
		if ncc, lag := g711BestLagNCC(linear, mono8k, 2); ncc < 0.95 {
			t.Fatalf("与源线性波形 NCC=%.4f（滞后 %d），期望≥0.95", ncc, lag)
		}
	})
	t.Run("PCMU→PCMA", func(t *testing.T) {
		wav := g711TestVoiceSamples(t, "../g722/testdata/voice_cc0.wav")
		mono8k := g711ReferenceResample(wav, 48000, 8000)
		src := encodeG711(t, CodecPCMU, mono8k)
		stream, err := New(Config{Input: CodecPCMU, Output: CodecPCMA})
		if err != nil {
			t.Fatal(err)
		}
		frames := g711PushChunked(t, stream, src, 97, 1, G711SampleRate, time.Second)
		linear, valid := g711CollectLinear(t, g711.Alaw, frames)
		if diff := valid - len(mono8k); diff < -4 || diff > 4 {
			t.Fatalf("有效样本=%d，期望≈%d（差 %d）", valid, len(mono8k), diff)
		}
		if ncc, lag := g711BestLagNCC(linear, mono8k, 2); ncc < 0.95 {
			t.Fatalf("与源线性波形 NCC=%.4f（滞后 %d），期望≥0.95", ncc, lag)
		}
	})
	t.Run("L16-48k→PCMA", func(t *testing.T) {
		wav := g711TestVoiceSamples(t, "../pcm/testdata/voice.wav")
		// RTP L16 为网络字节序（大端）：按 FormatL16 契约组包。
		var wavBE []byte
		for _, v := range wav {
			wavBE = binary.BigEndian.AppendUint16(wavBE, uint16(v))
		}
		stream, err := New(Config{Input: CodecPCM, Output: CodecPCMA, InputSampleRate: 48000, PCMFormat: pcm.FormatL16(1)})
		if err != nil {
			t.Fatal(err)
		}
		var frames []Frame
		sampleIdx := 0
		for offset := 0; offset < len(wavBE); offset += 320 {
			end := min(offset+320, len(wavBE))
			got, err := stream.Push(wavBE[offset:end], time.Second+samplesDuration(int64(sampleIdx), 48000))
			if err != nil {
				t.Fatal(err)
			}
			sampleIdx += (end - offset) / 2
			frames = append(frames, got...)
		}
		tail, err := stream.Flush()
		if err != nil {
			t.Fatal(err)
		}
		frames = append(frames, tail...)
		linear, valid := g711CollectLinear(t, g711.Alaw, frames)
		if diff := valid - pcmVoice8kSamples; diff < -10 || diff > 10 {
			t.Fatalf("有效样本=%d，期望≈%d（差 %d）", valid, pcmVoice8kSamples, diff)
		}
		ref8k := g711ReferenceResample(wav, 48000, 8000)
		good, bad, minNCC := g711FrameAgreement(linear, ref8k, frameParams)
		if bad > frameParams.maxBadFrames {
			t.Fatalf("帧级对照不达标帧=%d（最低帧 NCC=%.4f），期望≤%d", bad, minNCC, frameParams.maxBadFrames)
		}
		if bad > 0 && minNCC < frameParams.minBadFrameNCC {
			t.Fatalf("不达标帧最低 NCC=%.4f 低于 %.2f：输出与参考失去正相关", minNCC, frameParams.minBadFrameNCC)
		}
		if good == 0 {
			t.Fatal("无达标帧")
		}
	})
	t.Run("L16-48k→PCMU", func(t *testing.T) {
		wav := g711TestVoiceSamples(t, "../pcm/testdata/voice.wav")
		var wavBE []byte
		for _, v := range wav {
			wavBE = binary.BigEndian.AppendUint16(wavBE, uint16(v))
		}
		stream, err := New(Config{Input: CodecPCM, Output: CodecPCMU, InputSampleRate: 48000, PCMFormat: pcm.FormatL16(1)})
		if err != nil {
			t.Fatal(err)
		}
		var frames []Frame
		sampleIdx := 0
		for offset := 0; offset < len(wavBE); offset += 320 {
			end := min(offset+320, len(wavBE))
			got, err := stream.Push(wavBE[offset:end], time.Second+samplesDuration(int64(sampleIdx), 48000))
			if err != nil {
				t.Fatal(err)
			}
			sampleIdx += (end - offset) / 2
			frames = append(frames, got...)
		}
		tail, err := stream.Flush()
		if err != nil {
			t.Fatal(err)
		}
		frames = append(frames, tail...)
		linear, valid := g711CollectLinear(t, g711.Mulaw, frames)
		if diff := valid - pcmVoice8kSamples; diff < -10 || diff > 10 {
			t.Fatalf("有效样本=%d，期望≈%d（差 %d）", valid, pcmVoice8kSamples, diff)
		}
		ref8k := g711ReferenceResample(wav, 48000, 8000)
		good, bad, minNCC := g711FrameAgreement(linear, ref8k, frameParams)
		if bad > frameParams.maxBadFrames {
			t.Fatalf("帧级对照不达标帧=%d（最低帧 NCC=%.4f），期望≤%d", bad, minNCC, frameParams.maxBadFrames)
		}
		if bad > 0 && minNCC < frameParams.minBadFrameNCC {
			t.Fatalf("不达标帧最低 NCC=%.4f 低于 %.2f：输出与参考失去正相关", minNCC, frameParams.minBadFrameNCC)
		}
		if good == 0 {
			t.Fatal("无达标帧")
		}
	})
	t.Run("AAC-48k→PCMA", func(t *testing.T) {
		wav := g711TestVoiceSamples(t, "../pcm/testdata/voice.wav")
		units := g711EncodeAAC48k(t, wav)
		asc := encodeTestASC(t, 48000)
		stream, err := New(Config{Input: CodecAAC, Output: CodecPCMA, ASC: asc})
		if err != nil {
			t.Fatal(err)
		}
		var frames []Frame
		for idx, unit := range units {
			got, err := stream.Push(unit, time.Second+samplesDuration(int64(idx*AACFrameSamples), 48000))
			if err != nil {
				t.Fatal(err)
			}
			frames = append(frames, got...)
		}
		tail, err := stream.Flush()
		if err != nil {
			t.Fatal(err)
		}
		frames = append(frames, tail...)
		linear, valid := g711CollectLinear(t, g711.Alaw, frames)
		wantValid := len(units) * AACFrameSamples * 8000 / 48000
		if diff := valid - wantValid; diff < -20 || diff > 20 {
			t.Fatalf("有效样本=%d，期望≈%d（差 %d）", valid, wantValid, diff)
		}
		g711AssertAACAgainstWav(t, linear, wav, frameParams, aacPrimingLagSamples)
	})
	t.Run("AAC-48k→PCMU", func(t *testing.T) {
		wav := g711TestVoiceSamples(t, "../pcm/testdata/voice.wav")
		units := g711EncodeAAC48k(t, wav)
		asc := encodeTestASC(t, 48000)
		stream, err := New(Config{Input: CodecAAC, Output: CodecPCMU, ASC: asc})
		if err != nil {
			t.Fatal(err)
		}
		var frames []Frame
		for idx, unit := range units {
			got, err := stream.Push(unit, time.Second+samplesDuration(int64(idx*AACFrameSamples), 48000))
			if err != nil {
				t.Fatal(err)
			}
			frames = append(frames, got...)
		}
		tail, err := stream.Flush()
		if err != nil {
			t.Fatal(err)
		}
		frames = append(frames, tail...)
		linear, valid := g711CollectLinear(t, g711.Mulaw, frames)
		wantValid := len(units) * AACFrameSamples * 8000 / 48000
		if diff := valid - wantValid; diff < -20 || diff > 20 {
			t.Fatalf("有效样本=%d，期望≈%d（差 %d）", valid, wantValid, diff)
		}
		g711AssertAACAgainstWav(t, linear, wav, frameParams, aacPrimingLagSamples)
	})
	t.Run("G722→PCMA", func(t *testing.T) {
		payload, err := os.ReadFile("../g722/testdata/voice_cc0.g722")
		if err != nil {
			t.Fatal(err)
		}
		ref16k, err := os.ReadFile("../g722/testdata/voice_ffmpeg_ref.pcm")
		if err != nil {
			t.Fatal(err)
		}
		refSamples := make([]int16, len(ref16k)/2)
		for i := range refSamples {
			refSamples[i] = int16(binary.LittleEndian.Uint16(ref16k[i*2:]))
		}
		ref8k := g711ReferenceResample(refSamples, 16000, 8000)
		stream, err := New(Config{Input: CodecG722, Output: CodecPCMA})
		if err != nil {
			t.Fatal(err)
		}
		frames := g711PushChunked(t, stream, payload, 97, 1, g722.RTPClockRate, time.Second)
		linear, valid := g711CollectLinear(t, g711.Alaw, frames)
		if diff := valid - cc0Voice8kSamples; diff < -4 || diff > 4 {
			t.Fatalf("有效样本=%d，期望≈%d（差 %d）", valid, cc0Voice8kSamples, diff)
		}
		if ncc, lag := g711BestLagNCC(linear, ref8k, 2); ncc < 0.95 {
			t.Fatalf("与 FFmpeg G722 离线解码参考 NCC=%.4f（滞后 %d），期望≥0.95", ncc, lag)
		}
	})
	t.Run("G722→PCMU", func(t *testing.T) {
		payload, err := os.ReadFile("../g722/testdata/voice_cc0.g722")
		if err != nil {
			t.Fatal(err)
		}
		ref16k, err := os.ReadFile("../g722/testdata/voice_ffmpeg_ref.pcm")
		if err != nil {
			t.Fatal(err)
		}
		refSamples := make([]int16, len(ref16k)/2)
		for i := range refSamples {
			refSamples[i] = int16(binary.LittleEndian.Uint16(ref16k[i*2:]))
		}
		ref8k := g711ReferenceResample(refSamples, 16000, 8000)
		stream, err := New(Config{Input: CodecG722, Output: CodecPCMU})
		if err != nil {
			t.Fatal(err)
		}
		frames := g711PushChunked(t, stream, payload, 97, 1, g722.RTPClockRate, time.Second)
		linear, valid := g711CollectLinear(t, g711.Mulaw, frames)
		if diff := valid - cc0Voice8kSamples; diff < -4 || diff > 4 {
			t.Fatalf("有效样本=%d，期望≈%d（差 %d）", valid, cc0Voice8kSamples, diff)
		}
		if ncc, lag := g711BestLagNCC(linear, ref8k, 2); ncc < 0.95 {
			t.Fatalf("与 FFmpeg G722 离线解码参考 NCC=%.4f（滞后 %d），期望≥0.95", ncc, lag)
		}
	})
	t.Run("G726RTP→PCMA", func(t *testing.T) {
		payload, err := os.ReadFile("../g726/testdata/voice_cc0_rtp.g726")
		if err != nil {
			t.Fatal(err)
		}
		refPCM, err := os.ReadFile("../g726/testdata/voice_rtp_ref.pcm")
		if err != nil {
			t.Fatal(err)
		}
		refSamples := make([]int16, len(refPCM)/2)
		for i := range refSamples {
			refSamples[i] = int16(binary.LittleEndian.Uint16(refPCM[i*2:]))
		}
		stream, err := New(Config{Input: CodecG726, Output: CodecPCMA})
		if err != nil {
			t.Fatal(err)
		}
		frames := g711PushChunked(t, stream, payload, 97, 2, g726.RTPClockRate, time.Second)
		linear, valid := g711CollectLinear(t, g711.Alaw, frames)
		if diff := valid - cc0Voice8kSamples; diff < -4 || diff > 4 {
			t.Fatalf("有效样本=%d，期望≈%d（差 %d）", valid, cc0Voice8kSamples, diff)
		}
		if ncc, lag := g711BestLagNCC(linear, refSamples, 2); ncc < 0.95 {
			t.Fatalf("与 FFmpeg G726 离线解码参考 NCC=%.4f（滞后 %d），期望≥0.95", ncc, lag)
		}
	})
	t.Run("G726RTP→PCMU", func(t *testing.T) {
		payload, err := os.ReadFile("../g726/testdata/voice_cc0_rtp.g726")
		if err != nil {
			t.Fatal(err)
		}
		refPCM, err := os.ReadFile("../g726/testdata/voice_rtp_ref.pcm")
		if err != nil {
			t.Fatal(err)
		}
		refSamples := make([]int16, len(refPCM)/2)
		for i := range refSamples {
			refSamples[i] = int16(binary.LittleEndian.Uint16(refPCM[i*2:]))
		}
		stream, err := New(Config{Input: CodecG726, Output: CodecPCMU})
		if err != nil {
			t.Fatal(err)
		}
		frames := g711PushChunked(t, stream, payload, 97, 2, g726.RTPClockRate, time.Second)
		linear, valid := g711CollectLinear(t, g711.Mulaw, frames)
		if diff := valid - cc0Voice8kSamples; diff < -4 || diff > 4 {
			t.Fatalf("有效样本=%d，期望≈%d（差 %d）", valid, cc0Voice8kSamples, diff)
		}
		if ncc, lag := g711BestLagNCC(linear, refSamples, 2); ncc < 0.95 {
			t.Fatalf("与 FFmpeg G726 离线解码参考 NCC=%.4f（滞后 %d），期望≥0.95", ncc, lag)
		}
	})
	t.Run("LATM→PCMA", func(t *testing.T) {
		linear, valid := g711RunLATM(t, g711.Alaw)
		if diff := valid - latmVoice8kSamples; diff < -20 || diff > 20 {
			t.Fatalf("有效样本=%d，期望≈%d（差 %d）", valid, latmVoice8kSamples, diff)
		}
		refWav := g711TestVoiceSamples(t, "../latm/testdata/reference.wav")
		ref8k := g711ReferenceResample(refWav, 44100, 8000)
		// reference.loas 编码时注入了 AAC priming：输出相对源 WAV 滞后
		// 1024×8000/44100≈186 个 8kHz 样本，对照前先裁掉。loas 由 FFmpeg
		// AAC 编码器离线生成，其心理声模型与 share 解码路径的数值差异使
		// 高频擦音帧阈值宽于无损路径（不达标帧≤6、坏帧 NCC≥0.25）。
		latmParams := g711FrameAgreementParams{frameSamples: frameParams.frameSamples, search: 8, minFrameNCC: 0.85, maxBadFrames: 6, minBadFrameNCC: 0.25}
		g711AssertFrameAgreement(t, linear[latmPrimingLagSamples:], ref8k, latmParams)
	})
	t.Run("LATM→PCMU", func(t *testing.T) {
		linear, valid := g711RunLATM(t, g711.Mulaw)
		if diff := valid - latmVoice8kSamples; diff < -20 || diff > 20 {
			t.Fatalf("有效样本=%d，期望≈%d（差 %d）", valid, latmVoice8kSamples, diff)
		}
		refWav := g711TestVoiceSamples(t, "../latm/testdata/reference.wav")
		ref8k := g711ReferenceResample(refWav, 44100, 8000)
		// 同上：裁掉 AAC 编码 priming 滞后再对照，阈值口径一致。
		latmParams := g711FrameAgreementParams{frameSamples: frameParams.frameSamples, search: 8, minFrameNCC: 0.85, maxBadFrames: 6, minBadFrameNCC: 0.25}
		g711AssertFrameAgreement(t, linear[latmPrimingLagSamples:], ref8k, latmParams)
	})
}

// g711AssertFrameAgreement 统一执行帧级对照断言：不达标帧数、坏帧正相关
// 下限与达标帧数。
func g711AssertFrameAgreement(t *testing.T, output, reference []int16, p g711FrameAgreementParams) {
	t.Helper()
	good, bad, minNCC := g711FrameAgreement(output, reference, p)
	if bad > p.maxBadFrames {
		t.Fatalf("帧级对照不达标帧=%d（最低帧 NCC=%.4f），期望≤%d", bad, minNCC, p.maxBadFrames)
	}
	if bad > 0 && minNCC < p.minBadFrameNCC {
		t.Fatalf("不达标帧最低 NCC=%.4f 低于 %.2f：输出与参考失去正相关", minNCC, p.minBadFrameNCC)
	}
	if good == 0 {
		t.Fatal("无达标帧")
	}
}

// aacPrimingLagSamples 是 share AAC 编码器 1024 样本 priming 换算到
// 8kHz 输出时钟的滞后：1024×8000/48000 ≈ 171。
const aacPrimingLagSamples = 171

// latmPrimingLagSamples 是 reference.loas 编码注入的 AAC priming 换算到
// 8kHz 的滞后：1024×8000/44100 ≈ 186（诊断实测最优滞后 183~186）。
const latmPrimingLagSamples = 186

// g711EncodeAAC48k 用 share aac.Encoder（48kHz 单声道）把线性样本编码为
// AAC access unit 序列（含 Finish 补齐帧）。编码器正确性由 aac 包自身
// 测试负责；此处仅构造被测解码链的输入。
func g711EncodeAAC48k(t *testing.T, wav []int16) [][]byte {
	t.Helper()
	encoder, err := aac.NewEncoder(aac.EncoderConfig{SampleRate: 48000, Channels: 1})
	if err != nil {
		t.Fatal(err)
	}
	var units [][]byte
	emit := func(f aac.Frame) error {
		units = append(units, append([]byte(nil), f.Data...))
		return nil
	}
	full := len(wav) / AACFrameSamples * AACFrameSamples
	for offset := 0; offset < full; offset += AACFrameSamples {
		if err := encoder.Encode(wav[offset:offset+AACFrameSamples], emit); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := encoder.Finish(emit); err != nil {
		t.Fatal(err)
	}
	return units
}

// g711AssertAACAgainstWav 把 AAC 解码+律转+重采样输出与源 WAV 线性波形
// 做帧级对照：跳过输出头部 AAC priming 换算样本后，按 20ms 帧对照。
// AAC 有损压缩使帧 NCC 略低于无损路径，用宽帧对齐（±8）与稍低阈值。
func g711AssertAACAgainstWav(t *testing.T, output, wav []int16, base g711FrameAgreementParams, primingLag int) {
	t.Helper()
	ref8k := g711ReferenceResample(wav, 48000, 8000)
	if primingLag >= len(output) {
		t.Fatalf("输出 %d 短于 priming 偏移 %d", len(output), primingLag)
	}
	trimmed := output[primingLag:]
	// AAC 有损压缩与 share encoder 心声模型使高频弱帧 NCC 低于无损路径：
	// 不达标帧≤base+2（约 15%），坏帧仍须 NCC≥0.35 保持正相关。
	params := g711FrameAgreementParams{frameSamples: base.frameSamples, search: 8, minFrameNCC: 0.85, maxBadFrames: base.maxBadFrames + 2, minBadFrameNCC: 0.35}
	good, bad, minNCC := g711FrameAgreement(trimmed, ref8k, params)
	if bad > params.maxBadFrames {
		t.Fatalf("AAC 帧级对照不达标帧=%d（最低帧 NCC=%.4f），期望≤%d", bad, minNCC, params.maxBadFrames)
	}
	if bad > 0 && minNCC < params.minBadFrameNCC {
		t.Fatalf("AAC 不达标帧最低 NCC=%.4f 低于 %.2f：输出与参考失去正相关", minNCC, params.minBadFrameNCC)
	}
	if good == 0 {
		t.Fatal("无达标帧")
	}
}

// g711RunLATM 解封装 reference.loas 并经 share 转码到目标律，返回线性
// 输出与有效样本合计。
func g711RunLATM(t *testing.T, outLaw g711.Law) ([]int16, int) {
	t.Helper()
	loas, err := os.ReadFile("../latm/testdata/reference.loas")
	if err != nil {
		t.Fatal(err)
	}
	var reference mpeg4audio.AudioSyncStream
	if err := reference.Unmarshal(loas); err != nil {
		t.Fatal(err)
	}
	asc := encodeTestASC(t, 44100)
	stream, err := New(Config{Input: CodecLATM, Output: lawToCodec(t, outLaw), ASC: asc})
	if err != nil {
		t.Fatal(err)
	}
	var frames []Frame
	for idx, element := range reference.AudioMuxElements {
		got, err := stream.Push(element, samplesDuration(int64(idx*AACFrameSamples), 44100))
		if err != nil {
			t.Fatal(err)
		}
		frames = append(frames, got...)
	}
	tail, err := stream.Flush()
	if err != nil {
		t.Fatal(err)
	}
	frames = append(frames, tail...)
	return g711CollectLinear(t, outLaw, frames)
}
