// 文件说明：验证 LPCM、G.722 与 CC0 AAC-LC LATM 输入可转为真实可解码 AAC/Opus 帧。
package transcode

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
	"github.com/unitedrhino/audio/aac"
	"github.com/unitedrhino/audio/g722"
	"github.com/unitedrhino/audio/opus"
	"github.com/unitedrhino/audio/pcm"
)

// TestLPCMToAACAndOpus 覆盖 RTP 标准 L8/L16/L24 的两种目标编码。
func TestLPCMToAACAndOpus(t *testing.T) {
	for _, test := range []struct {
		name   string
		format pcm.Format
	}{
		{name: "L8", format: pcm.FormatL8(1)},
		{name: "L16", format: pcm.FormatL16(1)},
		{name: "L24", format: pcm.FormatL24(1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			payload := pcmTestPayload(test.format, voiceSamples(1600, 8000))
			for _, output := range []Codec{CodecAAC, CodecOpus} {
				t.Run(output.String(), func(t *testing.T) {
					stream, err := New(Config{Input: CodecPCM, Output: output, InputSampleRate: 8000, PCMFormat: test.format})
					if err != nil {
						t.Fatal(err)
					}
					frames := pushPCMTestFrames(t, stream, payload, test.format.FrameSize(), 8000, 0)
					if got, ok := stream.ExpectedInputPTS(); !ok || got != 200*time.Millisecond {
						t.Fatalf("LPCM 下一 PTS=(%s,%t)，期望 (200ms,true)", got, ok)
					}
					tail, err := stream.Flush()
					if err != nil {
						t.Fatal(err)
					}
					frames = append(frames, tail...)
					if decodedAudioEnergy(t, output, stream.AudioSpecificConfig(), frames) == 0 {
						t.Fatal("LPCM 转换后音频为静音")
					}
				})
			}
		})
	}
}

// TestMalformedLPCMRemainsFailed 验证不完整 RTP 样本帧不能在冲刷或重置时被当成成功。
func TestMalformedLPCMRemainsFailed(t *testing.T) {
	for _, output := range []Codec{CodecAAC, CodecOpus} {
		t.Run(output.String(), func(t *testing.T) {
			stream, err := New(Config{Input: CodecPCM, Output: output, InputSampleRate: 8000, PCMFormat: pcm.FormatL16(1)})
			if err != nil {
				t.Fatal(err)
			}
			if frames, err := stream.Push([]byte{1}, 0); !errors.Is(err, ErrInvalidFrame) || len(frames) != 0 {
				t.Fatalf("不完整样本必须失败且不能输出音频: frames=%d err=%v", len(frames), err)
			}
			for i := 0; i < 2; i++ {
				if frames, err := stream.Flush(); !errors.Is(err, ErrInvalidFrame) || len(frames) != 0 {
					t.Fatalf("第 %d 次冲刷应保留原错误: frames=%d err=%v", i+1, len(frames), err)
				}
			}
			if err := stream.Reset(); !errors.Is(err, ErrInvalidFrame) {
				t.Fatalf("重置不应清除原错误: %v", err)
			}
		})
	}
}

// TestG722ToAACAndOpusUsesRTPClock 验证真实 CC0 G.722 人声以 8 kHz RTP 时钟推进、16 kHz PCM 解码后可转 AAC/Opus。
func TestG722ToAACAndOpusUsesRTPClock(t *testing.T) {
	payload, err := os.ReadFile("../g722/testdata/voice_cc0.g722")
	if err != nil {
		t.Fatal(err)
	}
	payload = payload[:min(len(payload), 4000)]
	payload = payload[:len(payload)/160*160]
	if len(payload) == 0 {
		t.Fatal("CC0 G.722 人声样本过短")
	}
	for _, output := range []Codec{CodecAAC, CodecOpus} {
		t.Run(output.String(), func(t *testing.T) {
			stream, err := New(Config{Input: CodecG722, Output: output})
			if err != nil {
				t.Fatal(err)
			}
			frames := pushPCMTestFrames(t, stream, payload, 1, g722.RTPClockRate, time.Second)
			want := time.Second + samplesDuration(int64(len(payload)), g722.RTPClockRate)
			if got, ok := stream.ExpectedInputPTS(); !ok || got != want {
				t.Fatalf("G.722 下一 PTS=(%s,%t)，期望 (%s,true)", got, ok, want)
			}
			tail, err := stream.Flush()
			if err != nil {
				t.Fatal(err)
			}
			frames = append(frames, tail...)
			if decodedAudioEnergy(t, output, stream.AudioSpecificConfig(), frames) == 0 {
				t.Fatal("G.722 转换后音频为静音")
			}
		})
	}
}

// TestAACLC_LATMToAACAndOpusCC0 验证 FFmpeg 预制的 CC0 人声 LATM 样本经纯 Go LATM/AAC 解码后可转 AAC/Opus。
func TestAACLC_LATMToAACAndOpusCC0(t *testing.T) {
	loas, err := os.ReadFile("../latm/testdata/reference.loas")
	if err != nil {
		t.Fatal(err)
	}
	var reference mpeg4audio.AudioSyncStream
	if err := reference.Unmarshal(loas); err != nil {
		t.Fatalf("解析 CC0 LATM 参考流失败: %v", err)
	}
	if len(reference.AudioMuxElements) < 10 {
		t.Fatalf("CC0 LATM 参考帧数不足: %d", len(reference.AudioMuxElements))
	}
	asc := encodeTestASC(t, 44100)
	for _, output := range []Codec{CodecAAC, CodecOpus} {
		t.Run(output.String(), func(t *testing.T) {
			stream, err := New(Config{Input: CodecLATM, Output: output, ASC: asc})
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
			if decodedAudioEnergy(t, output, stream.AudioSpecificConfig(), frames) == 0 {
				t.Fatal("LATM 转换后音频为静音")
			}
		})
	}
}

// TestNewRejectsLATMWithoutASC 固化 LATM 未提供音频配置时不得猜测或静默回退。
func TestNewRejectsLATMWithoutASC(t *testing.T) {
	if _, err := New(Config{Input: CodecLATM, Output: CodecOpus}); err == nil {
		t.Fatal("LATM 缺少 ASC 必须失败")
	}
}

// pushPCMTestFrames 按完整 RTP 采样帧分片送入 Stream。
func pushPCMTestFrames(t *testing.T, stream *Stream, payload []byte, frameBytes, clockRate int, origin time.Duration) []Frame {
	t.Helper()
	const packetFrames = 160
	var frames []Frame
	for offset := 0; offset < len(payload); {
		end := min(offset+frameBytes*packetFrames, len(payload))
		pts := origin + samplesDuration(int64(offset/frameBytes), clockRate)
		got, err := stream.Push(payload[offset:end], pts)
		if err != nil {
			t.Fatalf("Push offset=%d: %v", offset, err)
		}
		frames = append(frames, got...)
		offset = end
	}
	return frames
}

// pcmTestPayload 把确定性人声样本编码为 RTP 标准 L8/L16/L24 输入字节序。
func pcmTestPayload(format pcm.Format, samples []int16) []byte {
	payload := make([]byte, len(samples)*format.SampleSize())
	for index, sample := range samples {
		switch format.BitDepth {
		case 8:
			payload[index] = byte(int(sample>>8) + 128)
		case 16:
			binary.BigEndian.PutUint16(payload[index*2:], uint16(sample))
		case 24:
			value := uint32(int32(sample) << 8)
			payload[index*3] = byte(value >> 16)
			payload[index*3+1] = byte(value >> 8)
			payload[index*3+2] = byte(value)
		}
	}
	return payload
}

// decodedAudioEnergy 用项目纯 Go 解码器独立解开输出帧并累计非静音能量。
func decodedAudioEnergy(t *testing.T, codec Codec, asc []byte, frames []Frame) uint64 {
	t.Helper()
	if len(frames) == 0 {
		t.Fatal("转换未产生音频帧")
	}
	var total uint64
	if codec == CodecAAC {
		decoder, err := aac.NewDecoder(asc)
		if err != nil {
			t.Fatal(err)
		}
		pcm := make([]int16, AACFrameSamples*decoder.Channels())
		for _, frame := range frames {
			n, decodeErr := decoder.Decode(frame.Payload, pcm)
			if decodeErr != nil || n != AACFrameSamples {
				t.Fatalf("AAC 解码失败: samples=%d err=%v", n, decodeErr)
			}
			total += sampleEnergy(pcm[:n*decoder.Channels()])
		}
		return total
	}
	decoder, err := opus.NewDecoder(OpusSampleRate, 1)
	if err != nil {
		t.Fatal(err)
	}
	pcm := make([]int16, 5760)
	for _, frame := range frames {
		n, decodeErr := decoder.Decode(frame.Payload, pcm)
		if decodeErr != nil || n != opusSamplesPerFrame {
			t.Fatalf("Opus 解码失败: samples=%d err=%v", n, decodeErr)
		}
		total += sampleEnergy(pcm[:n])
	}
	return total
}

// sampleEnergy 累加 PCM 样本平方，供转码输出非静音断言使用。
func sampleEnergy(samples []int16) uint64 {
	var total uint64
	for _, sample := range samples {
		value := int64(sample)
		total += uint64(value * value)
	}
	return total
}

// TestAACOutputIndependentFFmpegDecodeCC0 用 FFmpeg 独立解码 CC0 G.722 人声的纯 Go AAC 转码结果。
func TestAACOutputIndependentFFmpegDecodeCC0(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("未安装 FFmpeg，跳过独立 AAC 解码验证")
	}
	payload, err := os.ReadFile("../g722/testdata/voice_cc0.g722")
	if err != nil {
		t.Fatal(err)
	}
	payload = payload[:min(len(payload), 4000)]
	payload = payload[:len(payload)/160*160]
	stream, err := New(Config{Input: CodecG722, Output: CodecAAC})
	if err != nil {
		t.Fatal(err)
	}
	frames := pushPCMTestFrames(t, stream, payload, 1, g722.RTPClockRate, time.Second)
	tail, err := stream.Flush()
	if err != nil {
		t.Fatal(err)
	}
	frames = append(frames, tail...)
	accessUnits := make([][]byte, len(frames))
	for index, frame := range frames {
		accessUnits[index] = frame.Payload
	}
	adts := encodeTestADTS(t, stream.AudioSpecificConfig(), accessUnits)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-f", "aac", "-i", "pipe:0", "-f", "s16le", "-acodec", "pcm_s16le", "pipe:1")
	cmd.Stdin = bytes.NewReader(adts)
	var decoded, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &decoded, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("FFmpeg 独立解码 AAC 失败: %v %s", err, stderr.String())
	}
	var total uint64
	for offset := 0; offset+1 < decoded.Len(); offset += 2 {
		sample := int64(int16(binary.LittleEndian.Uint16(decoded.Bytes()[offset:])))
		total += uint64(sample * sample)
	}
	if total == 0 {
		t.Fatal("FFmpeg 独立解码出的 AAC 人声为静音")
	}
}

// encodeTestADTS 将 AAC-LC 裸 access unit 加上独立解码所需的 ADTS 头。
func encodeTestADTS(t *testing.T, asc []byte, accessUnits [][]byte) []byte {
	t.Helper()
	config, err := aac.ParseASC(asc)
	if err != nil {
		t.Fatal(err)
	}
	indices := map[int]byte{96000: 0, 88200: 1, 64000: 2, 48000: 3, 44100: 4, 32000: 5, 24000: 6, 22050: 7, 16000: 8, 12000: 9, 11025: 10, 8000: 11, 7350: 12}
	sampleRateIndex, ok := indices[config.SampleRate]
	if !ok || config.Channels < 1 || config.Channels > 2 {
		t.Fatalf("ADTS 测试配置无效: %+v", config)
	}
	var out []byte
	for _, accessUnit := range accessUnits {
		frameLength := len(accessUnit) + 7
		if frameLength > 8191 {
			t.Fatalf("AAC access unit 超出 ADTS 长度字段: %d", frameLength)
		}
		header := [7]byte{0xff, 0xf1}
		header[2] = 1<<6 | sampleRateIndex<<2 | byte(config.Channels>>2)
		header[3] = byte(config.Channels&3)<<6 | byte(frameLength>>11)&3
		header[4] = byte(frameLength >> 3)
		header[5] = byte(frameLength&7)<<5 | 0x1f
		header[6] = 0xfc
		out = append(out, header[:]...)
		out = append(out, accessUnit...)
	}
	return out
}

// TestLATMOutputIndependentFFmpegDecodeCC0 用 FFmpeg 独立解码 CC0 LATM 人声的纯 Go LATM→AAC 转码结果。
func TestLATMOutputIndependentFFmpegDecodeCC0(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("未安装 FFmpeg，跳过独立 AAC 解码验证")
	}
	loas, err := os.ReadFile("../latm/testdata/reference.loas")
	if err != nil {
		t.Fatal(err)
	}
	var reference mpeg4audio.AudioSyncStream
	if err := reference.Unmarshal(loas); err != nil {
		t.Fatal(err)
	}
	asc := encodeTestASC(t, 44100)
	stream, err := New(Config{Input: CodecLATM, Output: CodecAAC, ASC: asc})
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
	accessUnits := make([][]byte, len(frames))
	for index, frame := range frames {
		accessUnits[index] = frame.Payload
	}
	adts := encodeTestADTS(t, stream.AudioSpecificConfig(), accessUnits)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-loglevel", "error", "-f", "aac", "-i", "pipe:0", "-f", "s16le", "-acodec", "pcm_s16le", "pipe:1")
	cmd.Stdin = bytes.NewReader(adts)
	var decoded, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &decoded, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("FFmpeg 独立解码 LATM 派生 AAC 失败: %v %s", err, stderr.String())
	}
	var total uint64
	for offset := 0; offset+1 < decoded.Len(); offset += 2 {
		sample := int64(int16(binary.LittleEndian.Uint16(decoded.Bytes()[offset:])))
		total += uint64(sample * sample)
	}
	if total == 0 {
		t.Fatal("FFmpeg 独立解码出的 LATM 派生 AAC 为静音")
	}
}
