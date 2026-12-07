// transcode_test.go 验证真实转换 API、帧时钟、Flush、错误语义及逐流隔离。
// 时钟口径：Frame.PTS 位于解码时间线（含编码器 priming），有效样本区间为
// [输出编码器延迟+输入priming, 输出编码器延迟+PCM总量)。
package transcode

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"testing"
	"time"

	"github.com/unitedrhino/audio/aac"
	"github.com/unitedrhino/audio/g711"
	"github.com/unitedrhino/audio/g726"
	"github.com/unitedrhino/audio/opus"
	"github.com/unitedrhino/audio/pcm"
)

// opusDelayDuration 返回 312 样本 pre-skip 的时长（6.5ms）。
func opusDelayDuration() time.Duration {
	return time.Duration(-312) * time.Second / OpusSampleRate
}

// aacDelayDuration 返回 1024 样本 priming 的时长。
func aacDelayDuration(rate int) time.Duration {
	return time.Duration(-AACFrameSamples) * time.Second / time.Duration(rate)
}

// 测试函数验证 G.711→Opus 的 20ms 分帧、pre-skip 冲刷与元信息标注。
func TestG711ToOpusTwentyMillisecondFrames(t *testing.T) {
	for _, codec := range []Codec{CodecPCMA, CodecPCMU} {
		t.Run(codec.String(), func(t *testing.T) {
			stream, err := New(Config{Input: codec, Output: CodecOpus, OpusBitrate: 32000})
			if err != nil {
				t.Fatal(err)
			}

			pcm := voiceSamples(400, G711SampleRate)
			payload := encodeG711(t, codec, pcm)
			var frames []Frame
			first, err := stream.Push(payload[:79], 3*time.Second)
			if err != nil || len(first) != 0 {
				t.Fatalf("首段输入: frames=%d err=%v", len(first), err)
			}
			secondPTS := 3*time.Second + samplesDuration(79, G711SampleRate)
			second, err := stream.Push(payload[79:160], secondPTS)
			if err != nil || len(second) != 0 {
				t.Fatalf("分片输入: frames=%d err=%v", len(second), err)
			}
			frames = append(frames, second...)
			third, err := stream.Push(payload[160:320], 3*time.Second+20*time.Millisecond)
			if err != nil {
				t.Fatal(err)
			}
			frames = append(frames, third...)
			fourth, err := stream.Push(payload[320:], 3*time.Second+40*time.Millisecond)
			if err != nil {
				t.Fatal(err)
			}
			frames = append(frames, fourth...)
			tail, err := stream.Flush()
			if err != nil {
				t.Fatal(err)
			}
			frames = append(frames, tail...)
			if len(frames) != 3 {
				t.Fatalf("输出帧数=%d，期望 3", len(frames))
			}
			// 有效样本区间 [312, 312+2400)：首帧 648，中帧 960，尾帧 792。
			wantValid := []int{648, 960, 792}
			delay := opusDelayDuration()
			for i, frame := range frames {
				if frame.Codec != CodecOpus || frame.SampleRate != OpusSampleRate {
					t.Fatalf("第 %d 帧编码信息错误: %+v", i, frame)
				}
				if len(frame.Payload) == 0 || frame.SamplesPerChannel != 960 || frame.ValidSamplesPerChannel != wantValid[i] {
					t.Fatalf("第 %d 帧长度信息错误: payload=%d samples=%d valid=%d", i, len(frame.Payload), frame.SamplesPerChannel, frame.ValidSamplesPerChannel)
				}
				if frame.PTS != 3*time.Second+delay+time.Duration(i)*FrameDuration || frame.Duration() != FrameDuration {
					t.Fatalf("第 %d 帧时钟错误: PTS=%s duration=%s", i, frame.PTS, frame.Duration())
				}
				if frame.ValidDuration() != time.Duration(wantValid[i])*time.Second/OpusSampleRate {
					t.Fatalf("第 %d 帧有效时长错误: %s", i, frame.ValidDuration())
				}
				if frame.CodecDelaySamples != 312 {
					t.Fatalf("Opus pre-skip=%d，期望 312", frame.CodecDelaySamples)
				}
			}
			// 全部有效样本合计必须等于重采样后的 PCM 总量（400×6）。
			totalValid := 0
			for _, frame := range frames {
				totalValid += frame.ValidSamplesPerChannel
			}
			if totalValid != 2400 {
				t.Fatalf("有效样本合计=%d，期望 2400", totalValid)
			}
			// 首个带有效样本的帧 PTS 必须对齐输入起点 3s。
			if frames[0].PTS+time.Duration(frames[0].CodecDelaySamples)*time.Second/OpusSampleRate != 3*time.Second {
				t.Fatalf("有效音频起点=%s，期望 3s", frames[0].PTS+time.Duration(frames[0].CodecDelaySamples)*time.Second/OpusSampleRate)
			}
			if _, err := stream.Flush(); err != nil {
				t.Fatalf("重复 Flush 应成功: %v", err)
			}
			if _, err := stream.Push(payload[:1], 4*time.Second); !errors.Is(err, ErrClosed) {
				t.Fatalf("Flush 后 Push 应返回 ErrClosed，got %v", err)
			}
		})
	}
}

// 测试函数验证 Opus→G.711 的 20ms 分帧与输入 pre-skip 裁剪。
func TestOpusToG711TwentyMillisecondFrames(t *testing.T) {
	for _, codec := range []Codec{CodecPCMA, CodecPCMU} {
		t.Run(codec.String(), func(t *testing.T) {
			packets := encodeOpusPackets(t, 1, 32000, 3)
			stream, err := New(Config{Input: CodecOpus, Output: codec, InputCodecDelaySamples: inputDelaySamples(312)})
			if err != nil {
				t.Fatal(err)
			}
			var frames []Frame
			for i, packet := range packets {
				got, err := stream.Push(packet, 250*time.Millisecond+time.Duration(i)*FrameDuration)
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
			if len(frames) != 3 {
				t.Fatalf("输出帧数=%d，期望 3", len(frames))
			}
			// 输出 G.711 无编码器延迟，包 PTS 即包首样本时间；输入 pre-skip
			// 312@48k 占首帧 52 样本（6.5ms）。
			for i, frame := range frames {
				if frame.Codec != codec || frame.SampleRate != G711SampleRate || len(frame.Payload) != 160 {
					t.Fatalf("第 %d 帧格式错误: codec=%s rate=%d bytes=%d", i, frame.Codec, frame.SampleRate, len(frame.Payload))
				}
				if frame.SamplesPerChannel != 160 || frame.Duration() != FrameDuration {
					t.Fatalf("第 %d 帧样本信息错误: %+v", i, frame)
				}
				if frame.PTS != 250*time.Millisecond+time.Duration(i)*FrameDuration {
					t.Fatalf("第 %d 帧 PTS=%s", i, frame.PTS)
				}
			}
			if frames[0].ValidSamplesPerChannel != 108 {
				t.Fatalf("首帧有效样本=%d，期望 108（160-52）", frames[0].ValidSamplesPerChannel)
			}
			if frames[1].ValidSamplesPerChannel != 160 || frames[2].ValidSamplesPerChannel != 160 {
				t.Fatalf("后续帧有效样本错误: %d %d", frames[1].ValidSamplesPerChannel, frames[2].ValidSamplesPerChannel)
			}
			decoded := decodeG711(t, codec, frames[1].Payload)
			if energy(decoded) == 0 {
				t.Fatal("Opus→G.711 输出意外全静音")
			}
		})
	}
}

// TestOpusStereoToG711Downmix 验证立体声 Opus 输入可重采样并下混为单声道 G.711。
func TestOpusStereoToG711Downmix(t *testing.T) {
	packets := encodeOpusPackets(t, 2, 48000, 2)
	stream, err := New(Config{Input: CodecOpus, Output: CodecPCMA, OpusChannels: 2})
	if err != nil {
		t.Fatal(err)
	}
	var frames []Frame
	for i, packet := range packets {
		got, err := stream.Push(packet, 500*time.Millisecond+time.Duration(i)*FrameDuration)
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
	if len(frames) != 2 {
		t.Fatalf("输出帧数=%d，期望 2", len(frames))
	}
	for i, frame := range frames {
		if frame.Codec != CodecPCMA || len(frame.Payload) != 160 || frame.PTS != 500*time.Millisecond+time.Duration(i)*FrameDuration {
			t.Fatalf("立体声下混帧错误: %+v", frame)
		}
	}
	if energy(decodeG711(t, CodecPCMA, frames[0].Payload)) == 0 {
		t.Fatal("立体声下混输出意外全静音")
	}
}

// 测试函数验证 G.711→AAC 的 1024 样本分帧、priming 元信息与 PTS 对齐。
func TestG711ToAACAccessUnits(t *testing.T) {
	stream, err := New(Config{Input: CodecPCMA, Output: CodecAAC, AACSampleRate: 48000, AACBitrate: 64000})
	if err != nil {
		t.Fatal(err)
	}
	pcm := voiceSamples(400, G711SampleRate)
	payload := encodeG711(t, CodecPCMA, pcm)
	var frames []Frame
	for offset := 0; offset < len(payload); offset += 160 {
		end := min(offset+160, len(payload))
		got, err := stream.Push(payload[offset:end], 3*time.Second+samplesDuration(int64(offset), G711SampleRate))
		if err != nil {
			t.Fatalf("Push(%d): %v", offset, err)
		}
		frames = append(frames, got...)
	}
	tail, err := stream.Flush()
	if err != nil {
		t.Fatal(err)
	}
	frames = append(frames, tail...)
	// 重采样输出约 2400 PCM + 1024 priming → 4 个 1024 样本 AU。
	if len(frames) < 3 || len(frames) > 5 {
		t.Fatalf("AU 数=%d，期望 3~5", len(frames))
	}
	asc := stream.AudioSpecificConfig()
	if len(asc) == 0 {
		t.Fatal("AudioSpecificConfig 为空")
	}
	totalSamples := 0
	totalValid := 0
	for i, frame := range frames {
		if frame.Codec != CodecAAC || frame.SampleRate != 48000 || frame.SamplesPerChannel != AACFrameSamples {
			t.Fatalf("第 %d 帧格式错误: %+v", i, frame)
		}
		if len(frame.Payload) == 0 {
			t.Fatalf("第 %d 帧 payload 为空", i)
		}
		if frame.CodecDelaySamples != AACFrameSamples {
			t.Fatalf("第 %d 帧 CodecDelay=%d，期望 1024", i, frame.CodecDelaySamples)
		}
		if frame.PTS != 3*time.Second+aacDelayDuration(48000)+time.Duration(i)*samplesDuration(AACFrameSamples, 48000) {
			t.Fatalf("第 %d 帧 PTS=%s", i, frame.PTS)
		}
		totalSamples += frame.SamplesPerChannel
		totalValid += frame.ValidSamplesPerChannel
	}
	if frames[0].ValidSamplesPerChannel != 0 {
		t.Fatalf("首个 AU 应为纯 priming 预热: valid=%d", frames[0].ValidSamplesPerChannel)
	}
	if totalSamples < AACFrameSamples+2400 {
		t.Fatalf("AU 覆盖样本不足: total=%d", totalSamples)
	}
	if totalValid < 2300 || totalValid > 2400 {
		t.Fatalf("有效样本合计=%d，期望约 2400", totalValid)
	}
	if _, ok := stream.AACTrailer(); !ok {
		t.Fatal("Flush 后应能取到 AAC Trailer")
	}
	if _, err := stream.Push(payload[:1], 4*time.Second); !errors.Is(err, ErrClosed) {
		t.Fatalf("Flush 后 Push 应返回 ErrClosed，got %v", err)
	}

	// AAC access unit 必须能被 audio/aac 解码器还原。
	decoder, err := aac.NewDecoder(asc)
	if err != nil {
		t.Fatal(err)
	}
	var decoded []int16
	for _, frame := range frames {
		buf := make([]int16, AACFrameSamples)
		n, err := decoder.Decode(frame.Payload, buf)
		if err != nil || n != AACFrameSamples {
			t.Fatalf("AAC 解码失败: n=%d err=%v", n, err)
		}
		decoded = append(decoded, buf...)
	}
	if energy(decoded[1024:]) == 0 {
		t.Fatal("AAC 往返解码后意外全静音")
	}
}

// 测试函数验证 AAC→Opus 方向的分帧、priming 裁剪与输出时长覆盖。
func TestAACToOpusAccessUnits(t *testing.T) {
	units := encodeAACUnits(t, 48000, 3)
	asc := encodeTestASC(t, 48000)
	// 只取与整块输入对应的前 3 个 AU；Finish 冲刷出的补齐 AU 不属于源媒体。
	units = units[:3]
	stream, err := New(Config{Input: CodecAAC, Output: CodecOpus, ASC: asc, OpusBitrate: 32000, InputCodecDelaySamples: inputDelaySamples(AACFrameSamples)})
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
	// PCM 3072 + pre-skip 312 → 4 个 20ms 包。
	if len(frames) != 4 {
		t.Fatalf("输出帧数=%d，期望 4", len(frames))
	}
	totalValid := 0
	delay := opusDelayDuration()
	for i, frame := range frames {
		if frame.Codec != CodecOpus || frame.SampleRate != OpusSampleRate || frame.SamplesPerChannel != opusSamplesPerFrame {
			t.Fatalf("第 %d 帧格式错误: %+v", i, frame)
		}
		if frame.CodecDelaySamples != 312 {
			t.Fatalf("第 %d 帧 pre-skip=%d", i, frame.CodecDelaySamples)
		}
		if frame.PTS != delay+time.Duration(i)*FrameDuration {
			t.Fatalf("第 %d 帧 PTS=%s", i, frame.PTS)
		}
		totalValid += frame.ValidSamplesPerChannel
	}
	// 有效区间 [312+1024, 312+3072) = 2048 样本。
	if totalValid != 2048 {
		t.Fatalf("有效样本合计=%d，期望 2048", totalValid)
	}
	if frames[len(frames)-1].ValidSamplesPerChannel <= 0 || frames[len(frames)-1].ValidSamplesPerChannel >= opusSamplesPerFrame {
		t.Fatalf("尾帧应部分有效: %d", frames[len(frames)-1].ValidSamplesPerChannel)
	}
}

// 测试函数验证 Opus→AAC 方向的分帧与元信息。
func TestOpusToAACAccessUnits(t *testing.T) {
	packets := encodeOpusPackets(t, 1, 32000, 3)
	stream, err := New(Config{Input: CodecOpus, Output: CodecAAC, AACSampleRate: 48000, InputCodecDelaySamples: inputDelaySamples(312)})
	if err != nil {
		t.Fatal(err)
	}
	var frames []Frame
	for i, packet := range packets {
		got, err := stream.Push(packet, time.Duration(i)*FrameDuration)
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
	if len(frames) < 4 || len(frames) > 5 {
		t.Fatalf("AU 数=%d，期望 4~5", len(frames))
	}
	totalValid := 0
	for i, frame := range frames {
		if frame.Codec != CodecAAC || frame.SampleRate != 48000 || frame.SamplesPerChannel != AACFrameSamples {
			t.Fatalf("第 %d 帧格式错误: %+v", i, frame)
		}
		if frame.PTS != aacDelayDuration(48000)+time.Duration(i)*samplesDuration(AACFrameSamples, 48000) {
			t.Fatalf("第 %d 帧 PTS=%s", i, frame.PTS)
		}
		totalValid += frame.ValidSamplesPerChannel
	}
	// 有效区间 [1024+312, 1024+2880) = 2568 样本：输出 priming 1024 加输入
	// pre-skip 312 从头部裁剪，PCM 总量 2880。
	if totalValid != 2568 {
		t.Fatalf("有效样本合计=%d，期望 2568", totalValid)
	}
	if frames[0].ValidSamplesPerChannel != 0 {
		t.Fatalf("首个 AU 应为纯 priming: %d", frames[0].ValidSamplesPerChannel)
	}
}

// 测试函数验证 Opus 输入接受标准可变时长及聚合 packet。
func TestOpusInputSupportsVariablePacketDurations(t *testing.T) {
	for _, frameDurationMs := range []int{10, 20, 40, 60} {
		t.Run(fmt.Sprintf("%dms", frameDurationMs), func(t *testing.T) {
			encoder, err := opus.NewEncoder(opus.EncoderConfig{
				SampleRate: OpusSampleRate, Channels: 1, FrameDurationMs: frameDurationMs,
			})
			if err != nil {
				t.Fatal(err)
			}
			inputSamples := OpusSampleRate * frameDurationMs / 1000
			packet := make([]byte, 1276)
			n, err := encoder.Encode(voiceSamples(inputSamples, OpusSampleRate), packet)
			if err != nil {
				t.Fatal(err)
			}
			stream, err := New(Config{Input: CodecOpus, Output: CodecPCMA})
			if err != nil {
				t.Fatal(err)
			}
			frames, err := stream.Push(packet[:n], 250*time.Millisecond)
			if err != nil {
				t.Fatalf("Push(%dms): %v", frameDurationMs, err)
			}
			wantNextPTS := 250*time.Millisecond + time.Duration(frameDurationMs)*time.Millisecond
			if got, ok := stream.ExpectedInputPTS(); !ok || got != wantNextPTS {
				t.Fatalf("ExpectedInputPTS=(%s,%t)，期望 (%s,true)", got, ok, wantNextPTS)
			}
			tail, err := stream.Flush()
			if err != nil {
				t.Fatal(err)
			}
			frames = append(frames, tail...)
			validSamples := 0
			for i, frame := range frames {
				validSamples += frame.ValidSamplesPerChannel
				if frame.ValidSamplesKnown {
					t.Fatalf("未提供输入 delay 时有效样本不应被标记为已知: %+v", frame)
				}
				if frame.PTS != 250*time.Millisecond+time.Duration(i)*FrameDuration {
					t.Fatalf("第 %d 帧 PTS=%s", i, frame.PTS)
				}
			}
			wantValidSamples := inputSamples * G711SampleRate / OpusSampleRate
			if validSamples != wantValidSamples {
				t.Fatalf("有效输出样本=%d，期望 %d", validSamples, wantValidSamples)
			}
		})
	}
}

// 测试函数验证多个 20ms Opus 帧聚合在一个 packet 后按总时长推进输入时钟。
func TestOpusInputSupportsAggregatedPacket(t *testing.T) {
	packets := encodeOpusPackets(t, 1, 32000, 2)
	repacketizer, err := opus.NewRepacketizer()
	if err != nil {
		t.Fatal(err)
	}
	for _, packet := range packets {
		if err := repacketizer.Cat(packet); err != nil {
			t.Fatal(err)
		}
	}
	aggregated := make([]byte, 4096)
	n, err := repacketizer.Out(aggregated)
	if err != nil {
		t.Fatal(err)
	}
	aggregated = aggregated[:n]
	if aggregated[0]&0x03 == 0 {
		t.Fatal("测试 packet 未包含聚合帧")
	}

	stream, err := New(Config{Input: CodecOpus, Output: CodecPCMA})
	if err != nil {
		t.Fatal(err)
	}
	frames, err := stream.Push(aggregated, 500*time.Millisecond)
	if err != nil {
		t.Fatalf("Push(聚合 packet): %v", err)
	}
	wantNextPTS := 500*time.Millisecond + 2*FrameDuration
	if got, ok := stream.ExpectedInputPTS(); !ok || got != wantNextPTS {
		t.Fatalf("ExpectedInputPTS=(%s,%t)，期望 (%s,true)", got, ok, wantNextPTS)
	}
	tail, err := stream.Flush()
	if err != nil {
		t.Fatal(err)
	}
	frames = append(frames, tail...)
	validSamples := 0
	for _, frame := range frames {
		validSamples += frame.ValidSamplesPerChannel
		if frame.ValidSamplesKnown {
			t.Fatalf("聚合 Opus 输入未提供 delay 时有效样本不应被标记为已知: %+v", frame)
		}
	}
	if validSamples != 2*G711SampleRate*20/1000 {
		t.Fatalf("聚合 packet 有效输出样本=%d，期望 %d", validSamples, 2*G711SampleRate*20/1000)
	}
}

// 测试函数验证未提供 delay 与显式已知 delay 的有效样本语义。
func TestInputCodecDelayMetadata(t *testing.T) {
	t.Run("Opus", func(t *testing.T) {
		packets := encodeOpusPackets(t, 1, 32000, 3)
		cases := []struct {
			name      string
			delay     *int
			wantValid int
			wantKnown bool
		}{
			{name: "unknown", wantValid: 480},
			{name: "known-zero", delay: inputDelaySamples(0), wantValid: 480, wantKnown: true},
			{name: "known-312", delay: inputDelaySamples(312), wantValid: 428, wantKnown: true},
		}
		for _, testCase := range cases {
			t.Run(testCase.name, func(t *testing.T) {
				stream, err := New(Config{
					Input: CodecOpus, Output: CodecPCMA, InputCodecDelaySamples: testCase.delay,
				})
				if err != nil {
					t.Fatal(err)
				}
				var frames []Frame
				for i, packet := range packets {
					got, err := stream.Push(packet, 250*time.Millisecond+time.Duration(i)*FrameDuration)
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
				validSamples := 0
				for _, frame := range frames {
					validSamples += frame.ValidSamplesPerChannel
					if frame.ValidSamplesKnown != testCase.wantKnown {
						t.Fatalf("ValidSamplesKnown=%t，期望 %t", frame.ValidSamplesKnown, testCase.wantKnown)
					}
				}
				if validSamples != testCase.wantValid {
					t.Fatalf("有效样本=%d，期望 %d", validSamples, testCase.wantValid)
				}
			})
		}
	})

	t.Run("AAC", func(t *testing.T) {
		units := encodeAACUnits(t, 48000, 3)[:3]
		asc := encodeTestASC(t, 48000)
		cases := []struct {
			name      string
			delay     *int
			wantValid int
			wantKnown bool
		}{
			{name: "unknown", wantValid: 3072},
			{name: "known-zero", delay: inputDelaySamples(0), wantValid: 3072, wantKnown: true},
			{name: "known-1024", delay: inputDelaySamples(AACFrameSamples), wantValid: 2048, wantKnown: true},
		}
		for _, testCase := range cases {
			t.Run(testCase.name, func(t *testing.T) {
				stream, err := New(Config{
					Input: CodecAAC, Output: CodecOpus, ASC: asc,
					InputCodecDelaySamples: testCase.delay,
				})
				if err != nil {
					t.Fatal(err)
				}
				var frames []Frame
				for i, unit := range units {
					got, err := stream.Push(unit, time.Duration(i)*samplesDuration(AACFrameSamples, 48000))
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
				validSamples := 0
				for _, frame := range frames {
					validSamples += frame.ValidSamplesPerChannel
					if frame.ValidSamplesKnown != testCase.wantKnown {
						t.Fatalf("ValidSamplesKnown=%t，期望 %t", frame.ValidSamplesKnown, testCase.wantKnown)
					}
				}
				if validSamples != testCase.wantValid {
					t.Fatalf("有效样本=%d，期望 %d", validSamples, testCase.wantValid)
				}
			})
		}
	})
}

// 测试函数验证 PTS 间断拒绝、实例隔离与采样时钟推算。
func TestTimestampDiscontinuityIsStickyAndStreamLocal(t *testing.T) {
	streamA, err := New(Config{Input: CodecPCMU, Output: CodecOpus})
	if err != nil {
		t.Fatal(err)
	}
	streamB, err := New(Config{Input: CodecPCMU, Output: CodecOpus})
	if err != nil {
		t.Fatal(err)
	}
	packet := encodeG711(t, CodecPCMU, voiceSamples(160, G711SampleRate))
	if _, err := streamA.Push(packet, 0); err != nil {
		t.Fatal(err)
	}
	if next, ok := streamA.ExpectedInputPTS(); !ok || next != FrameDuration {
		t.Fatalf("下一个输入 PTS=(%s,%t)，期望 (%s,true)", next, ok, FrameDuration)
	}
	_, firstErr := streamA.Push(packet, 2*FrameDuration)
	if !errors.Is(firstErr, ErrTimestampDiscontinuity) {
		t.Fatalf("PTS 间断应被拒绝，got %v", firstErr)
	}
	_, secondErr := streamA.Push(packet, FrameDuration)
	if secondErr != firstErr {
		t.Fatalf("PTS 错误应 sticky: first=%v second=%v", firstErr, secondErr)
	}
	if _, err := streamB.Push(packet, 5*time.Second); err != nil {
		t.Fatalf("另一流不应受影响: %v", err)
	}
	if _, err := streamB.Flush(); err != nil {
		t.Fatalf("另一流 Flush 不应受影响: %v", err)
	}
}

// 测试函数验证 Flush 补齐、Reset、payload 所有权与新流 PTS 基准。
func TestFlushPaddingResetAndPayloadOwnership(t *testing.T) {
	stream, err := New(Config{Input: CodecPCMA, Output: CodecOpus, OpusChannels: 2})
	if err != nil {
		t.Fatal(err)
	}
	payload := encodeG711(t, CodecPCMA, voiceSamples(40, G711SampleRate))
	frames, err := stream.Push(payload, 7*time.Second)
	if err != nil || len(frames) != 0 {
		t.Fatalf("短帧不应提前编码: frames=%d err=%v", len(frames), err)
	}
	frames, err = stream.Flush()
	if err != nil {
		t.Fatal(err)
	}
	if len(frames) != 1 || frames[0].ValidSamplesPerChannel != 240 || frames[0].Duration() != FrameDuration {
		t.Fatalf("短流 Flush 尾帧错误: %+v", frames)
	}
	owned := append([]byte(nil), frames[0].Payload...)
	if _, err := stream.Push(payload, 8*time.Second); !errors.Is(err, ErrClosed) {
		t.Fatalf("Flush 后写入应拒绝: %v", err)
	}
	if err := stream.Reset(); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Push(payload, 9*time.Second); err != nil {
		t.Fatal(err)
	}
	again, err := stream.Flush()
	if err != nil || len(again) != 1 {
		t.Fatalf("Reset 后 Flush: frames=%d err=%v", len(again), err)
	}
	// PTS 位于解码时间线：新流起点 9s 减 pre-skip 6.5ms。
	if again[0].PTS != 9*time.Second+opusDelayDuration() {
		t.Fatalf("Reset 后 PTS=%s，期望 8.9935s", again[0].PTS)
	}
	if !bytes.Equal(frames[0].Payload, owned) {
		t.Fatal("先前返回的 Payload 被后续转换改写")
	}
}

// 测试函数验证配置校验覆盖 AAC 方向。
func TestConfigValidation(t *testing.T) {
	cases := []Config{
		{Input: CodecPCMA, Output: Codec(99)},
		{Input: Codec(99), Output: CodecOpus},
		{Input: CodecPCMA, Output: CodecOpus, OpusChannels: 3},
		{Input: CodecPCMU, Output: CodecOpus, OpusBitrate: -1},
		{Input: CodecOpus, Output: Codec(99)},
		{Input: CodecAAC, Output: CodecOpus},
		{Input: CodecAAC, Output: CodecAAC, ASC: []byte{0x12, 0x08}},
		{Input: CodecOpus, Output: CodecAAC, AACChannels: 3},
		{Input: CodecOpus, Output: CodecAAC, AACSampleRate: -1},
		{Input: CodecOpus, Output: CodecAAC, AACBitrate: -1},
		{Input: CodecOpus, Output: CodecPCMA, InputCodecDelaySamples: inputDelaySamples(-1)},
		{Input: CodecPCMA, Output: CodecOpus, InputCodecDelaySamples: inputDelaySamples(1)},
	}
	for _, cfg := range cases {
		if _, err := New(cfg); err == nil {
			t.Fatalf("非法配置應返回錯誤: %+v", cfg)
		}
	}
	if _, err := New(Config{Input: CodecPCMA, Output: CodecOpus}); err != nil {
		t.Fatalf("PCMA→Opus 配置應成功: %v", err)
	}
	if _, err := New(Config{Input: CodecOpus, Output: CodecPCMU}); err != nil {
		t.Fatalf("Opus→PCMU 配置應成功: %v", err)
	}
	if _, err := New(Config{Input: CodecPCMA, Output: CodecAAC}); err != nil {
		t.Fatalf("PCMA→AAC 配置應成功: %v", err)
	}
	if _, err := New(Config{Input: CodecOpus, Output: CodecAAC}); err != nil {
		t.Fatalf("Opus→AAC 配置應成功: %v", err)
	}
	if _, err := New(Config{Input: CodecAAC, Output: CodecOpus, ASC: []byte{0x12, 0x08}}); err != nil {
		t.Fatalf("AAC→Opus 配置應成功: %v", err)
	}
	if _, err := New(Config{Input: CodecPCMA, Output: CodecPCMU}); err != nil {
		t.Fatalf("PCMA→PCMU 配置應成功: %v", err)
	}
	if _, err := New(Config{Input: CodecPCMU, Output: CodecPCMA}); err != nil {
		t.Fatalf("PCMU→PCMA 配置應成功: %v", err)
	}
	if _, err := New(Config{Input: CodecPCMA, Output: CodecPCMA}); err == nil {
		t.Fatal("PCMA→PCMA 同律配置應返回錯誤")
	}
	if _, err := New(Config{Input: CodecPCM, Output: CodecPCMU, InputSampleRate: 8000, PCMFormat: pcm.FormatL16(1)}); err != nil {
		t.Fatalf("LPCM→PCMU 配置應成功: %v", err)
	}
	if _, err := New(Config{Input: CodecG722, Output: CodecPCMA}); err != nil {
		t.Fatalf("G722→PCMA 配置應成功: %v", err)
	}
	if _, err := New(Config{Input: CodecG726, Output: CodecPCMA}); err != nil {
		t.Fatalf("G726→PCMA 配置應成功: %v", err)
	}
	if _, err := New(Config{Input: CodecAAC, Output: CodecPCMU, ASC: []byte{0x12, 0x08}}); err != nil {
		t.Fatalf("AAC→PCMU 配置應成功: %v", err)
	}
	if _, err := New(Config{Input: CodecLATM, Output: CodecPCMU, ASC: []byte{0x12, 0x08}}); err != nil {
		t.Fatalf("LATM→PCMU 配置應成功: %v", err)
	}
}

// inputDelaySamples 返回供测试配置使用的输入 delay 样本数指针。
func inputDelaySamples(samples int) *int {
	return &samples
}

// encodeG711 使用 G.711 编码器把 PCM 测试样本转换为目标律 payload。
func encodeG711(t *testing.T, codec Codec, pcm []int16) []byte {
	t.Helper()
	law := g711.Alaw
	if codec == CodecPCMU {
		law = g711.Mulaw
	}
	var out bytes.Buffer
	encoder, err := g711.NewEncoder(law, &out)
	if err != nil {
		t.Fatal(err)
	}
	input := make([]byte, len(pcm)*2)
	for i, sample := range pcm {
		binary.LittleEndian.PutUint16(input[i*2:], uint16(sample))
	}
	if _, err := encoder.Write(input); err != nil {
		t.Fatal(err)
	}
	return append([]byte(nil), out.Bytes()...)
}

// decodeG711 用目标 G.711 律解码测试 payload，并返回交织 little-endian PCM。
func decodeG711(t *testing.T, codec Codec, payload []byte) []int16 {
	t.Helper()
	law := g711.Alaw
	if codec == CodecPCMU {
		law = g711.Mulaw
	}
	var out bytes.Buffer
	decoder, err := g711.NewDecoder(law, &out)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decoder.Write(payload); err != nil {
		t.Fatal(err)
	}
	pcm := make([]int16, out.Len()/2)
	for i := range pcm {
		pcm[i] = int16(binary.LittleEndian.Uint16(out.Bytes()[i*2:]))
	}
	return pcm
}

// encodeOpusPackets 使用纯 Go Opus 编码器生成连续测试 packet。
func encodeOpusPackets(t *testing.T, channels, bitrate, count int) [][]byte {
	t.Helper()
	encoder, err := opus.NewEncoder(opus.EncoderConfig{
		SampleRate:      OpusSampleRate,
		Channels:        channels,
		Bitrate:         bitrate,
		FrameDurationMs: frameDurationMs,
	})
	if err != nil {
		t.Fatal(err)
	}
	pcm := voiceSamples(opusSamplesPerFrame*count, OpusSampleRate)
	if channels == 2 {
		stereo := make([]int16, len(pcm)*2)
		for i, sample := range pcm {
			stereo[i*2], stereo[i*2+1] = sample, sample/2
		}
		pcm = stereo
	}
	packets := make([][]byte, 0, count)
	packet := make([]byte, 1276)
	frameValues := opusSamplesPerFrame * channels
	for i := 0; i < count; i++ {
		n, err := encoder.Encode(pcm[i*frameValues:(i+1)*frameValues], packet)
		if err != nil {
			t.Fatal(err)
		}
		packets = append(packets, append([]byte(nil), packet[:n]...))
	}
	return packets
}

// encodeTestASC 生成测试用 AAC-LC 单声道 ASC。
func encodeTestASC(t *testing.T, rate int) []byte {
	t.Helper()
	encoder, err := aac.NewEncoder(aac.EncoderConfig{SampleRate: rate, Channels: 1})
	if err != nil {
		t.Fatal(err)
	}
	asc := encoder.AudioSpecificConfig()
	if len(asc) == 0 {
		t.Fatal("ASC 为空")
	}
	return asc
}

// encodeAACUnits 用纯 Go AAC 编码器生成 count 个完整输入块的 access unit 序列。
func encodeAACUnits(t *testing.T, rate, count int) [][]byte {
	t.Helper()
	encoder, err := aac.NewEncoder(aac.EncoderConfig{SampleRate: rate, Channels: 1})
	if err != nil {
		t.Fatal(err)
	}
	pcm := voiceSamples(AACFrameSamples*count, rate)
	var units [][]byte
	emit := func(unit aac.Frame) error {
		units = append(units, append([]byte(nil), unit.Data...))
		return nil
	}
	// 整块逐次喂入，模拟逐帧输入；Finish 冲刷延后 AU 与补齐块。
	for i := 0; i < count; i++ {
		if err := encoder.Encode(pcm[i*AACFrameSamples:(i+1)*AACFrameSamples], emit); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := encoder.Finish(emit); err != nil {
		t.Fatal(err)
	}
	if len(units) < count {
		t.Fatalf("AAC 测试 AU 数=%d，期望至少 %d", len(units), count)
	}
	return units
}

// voiceSamples 生成用于检测帧与声道处理的确定性双频 PCM 样本。
func voiceSamples(samples, rate int) []int16 {
	pcm := make([]int16, samples)
	for i := range pcm {
		v := 0.35*math.Sin(2*math.Pi*220*float64(i)/float64(rate)) + 0.18*math.Sin(2*math.Pi*1200*float64(i)/float64(rate))
		pcm[i] = int16(math.Round(v * 32767))
	}
	return pcm
}

// energy 计算 PCM 样本能量，用于排除误报成功的全静音输出。
func energy(pcm []int16) uint64 {
	var total uint64
	for _, sample := range pcm {
		value := int64(sample)
		total += uint64(value * value)
	}
	return total
}

// TestG726RTPToAACAndOpusWithCC0Voice 验证 RFC 3551 G.726-32 真人语音可转为 AAC 与 Opus 并回解出非静音样本。
func TestG726RTPToAACAndOpusWithCC0Voice(t *testing.T) {
	payload, err := os.ReadFile("../g726/testdata/voice_cc0_rtp.g726")
	if err != nil {
		t.Fatal(err)
	}
	for _, output := range []Codec{CodecAAC, CodecOpus} {
		t.Run(output.String(), func(t *testing.T) {
			stream, err := New(Config{Input: CodecG726, Output: output})
			if err != nil {
				t.Fatal(err)
			}
			var frames []Frame
			for offset := 0; offset < len(payload); offset += 80 {
				end := min(offset+80, len(payload))
				pts := 2*time.Second + samplesDuration(int64(offset*2), g726.RTPClockRate)
				converted, pushErr := stream.Push(payload[offset:end], pts)
				if pushErr != nil {
					t.Fatalf("G726 Push(%d): %v", offset, pushErr)
				}
				frames = append(frames, converted...)
			}
			tail, err := stream.Flush()
			if err != nil {
				t.Fatalf("G726 Flush: %v", err)
			}
			frames = append(frames, tail...)
			if len(frames) == 0 {
				t.Fatal("G726 人声未产生输出帧")
			}
			var totalEnergy uint64
			if output == CodecAAC {
				decoder, decodeErr := aac.NewDecoder(stream.AudioSpecificConfig())
				if decodeErr != nil {
					t.Fatal(decodeErr)
				}
				pcm := make([]int16, AACFrameSamples)
				for _, frame := range frames {
					n, decodeErr := decoder.Decode(frame.Payload, pcm)
					if decodeErr != nil || n != AACFrameSamples {
						t.Fatalf("AAC 回解失败: samples=%d err=%v", n, decodeErr)
					}
					for _, sample := range pcm[:n] {
						value := int64(sample)
						totalEnergy += uint64(value * value)
					}
				}
			} else {
				decoder, decodeErr := opus.NewDecoder(OpusSampleRate, 1)
				if decodeErr != nil {
					t.Fatal(decodeErr)
				}
				pcm := make([]int16, maxOpusSamples)
				for _, frame := range frames {
					n, decodeErr := decoder.Decode(frame.Payload, pcm)
					if decodeErr != nil || n != frame.SamplesPerChannel {
						t.Fatalf("Opus 回解失败: samples=%d err=%v", n, decodeErr)
					}
					for _, sample := range pcm[:n] {
						value := int64(sample)
						totalEnergy += uint64(value * value)
					}
				}
			}
			if totalEnergy == 0 {
				t.Fatal("G726 人声输出回解后为静音")
			}
		})
	}
}

// TestG726RTPResetAfterFlushRebuildsDecoder 验证 Flush 后 Reset 可重建已关闭的状态化 G.726 解码器。
func TestG726RTPResetAfterFlushRebuildsDecoder(t *testing.T) {
	payload, err := os.ReadFile("../g726/testdata/voice_cc0_rtp.g726")
	if err != nil {
		t.Fatal(err)
	}
	stream, err := New(Config{Input: CodecG726, Output: CodecOpus})
	if err != nil {
		t.Fatal(err)
	}
	for cycle := 0; cycle < 2; cycle++ {
		if cycle > 0 {
			if err := stream.Reset(); err != nil {
				t.Fatalf("Reset(%d): %v", cycle, err)
			}
		}
		frames, err := stream.Push(payload[:80], time.Duration(cycle+1)*time.Second)
		if err != nil {
			t.Fatalf("Push(%d): %v", cycle, err)
		}
		tail, err := stream.Flush()
		if err != nil {
			t.Fatalf("Flush(%d): %v", cycle, err)
		}
		if len(frames)+len(tail) == 0 {
			t.Fatalf("cycle %d 未产生 Opus 输出帧", cycle)
		}
	}
}
