// 文件说明：覆盖 LATM 标准结构、拒绝边界、跨元素配置、丢包重置及独立人声样本解码。
package latm

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"testing"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
	"github.com/unitedrhino/audio/aac"
)

// TestStandardVector 验证 AAC-LC StreamMuxConfig 与 useSameStreamMux 两个标准位流向量。
func TestStandardVector(t *testing.T) {
	firstVector := []byte{0x20, 0x00, 0x13, 0x08, 0x1f, 0xe0, 0x28, 0x08, 0x10, 0x18, 0x20, 0x28}
	if generated := buildElement(defaultVectorConfig(), []byte{1, 2, 3, 4, 5}); !bytes.Equal(generated, firstVector) {
		t.Fatalf("配置向量构造错误: got=%x want=%x", generated, firstVector)
	}
	parser := NewParser()
	first, err := parser.ParseAudioMuxElement(firstVector)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first.ASC, []byte{0x13, 0x08}) || first.Config != (StreamConfig{SampleRate: 24000, Channels: 1, FrameSamples: 1024}) {
		t.Fatalf("首包 AAC 配置异常: ASC=%x config=%+v", first.ASC, first.Config)
	}
	if !bytes.Equal(first.Data, []byte{1, 2, 3, 4, 5}) {
		t.Fatalf("首包 AU=%x", first.Data)
	}

	// useSameStreamMux 向量与 mediacommon/v2.9.6 的 audio_mux_element_test.go 一致。
	sameVector := []byte{0x82, 0x80, 0x81, 0x01, 0x82, 0x02, 0x80}
	same, err := parser.ParseAudioMuxElement(sameVector)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(same.ASC, first.ASC) || same.Config != first.Config || !bytes.Equal(same.Data, []byte{1, 2, 3, 4, 5}) {
		t.Fatalf("复用配置结果异常: ASC=%x config=%+v AU=%x", same.ASC, same.Config, same.Data)
	}

	parser.Reset()
	if _, err := parser.ParseAudioMuxElement(sameVector); !errors.Is(err, ErrMissingConfig) {
		t.Fatalf("Reset 后复用旧配置错误=%v，期望 ErrMissingConfig", err)
	}
}

// TestRejectsUnsupportedStructures 验证未实现的 LATM 结构和 AAC profile 都显式失败。
func TestRejectsUnsupportedStructures(t *testing.T) {
	cases := []struct {
		name string
		edit func(*vectorConfig)
		want error
	}{
		{name: "audioMuxVersion 1", edit: func(c *vectorConfig) { c.audioMuxVersion = 1 }, want: ErrUnsupported},
		{name: "不同步子帧", edit: func(c *vectorConfig) { c.allStreamsSameTimeFraming = false }, want: ErrUnsupported},
		{name: "多子帧", edit: func(c *vectorConfig) { c.numSubFrames = 1 }, want: ErrUnsupported},
		{name: "多节目", edit: func(c *vectorConfig) { c.numPrograms = 1 }, want: ErrUnsupported},
		{name: "多层", edit: func(c *vectorConfig) { c.numLayers = 1 }, want: ErrUnsupported},
		{name: "非零帧长类型", edit: func(c *vectorConfig) { c.frameLengthType = 1 }, want: ErrUnsupported},
		{name: "附加数据", edit: func(c *vectorConfig) { c.otherDataPresent = true }, want: ErrUnsupported},
		{name: "CRC", edit: func(c *vectorConfig) { c.crcCheckPresent = true }, want: ErrUnsupported},
		{name: "HE-AAC SBR object type", edit: func(c *vectorConfig) { c.objectType = 5 }, want: ErrUnsupportedProfile},
		{name: "HE-AAC PS object type", edit: func(c *vectorConfig) { c.objectType = 29 }, want: ErrUnsupportedProfile},
		{name: "HE-AAC sync extension", edit: func(c *vectorConfig) { c.syncExtension = true }, want: ErrUnsupportedProfile},
		{name: "非 AAC-LC object type", edit: func(c *vectorConfig) { c.objectType = 1 }, want: ErrUnsupportedProfile},
		{name: "显式采样率", edit: func(c *vectorConfig) { c.sampleRateIndex = 15 }, want: ErrUnsupportedProfile},
		{name: "非标准声道配置", edit: func(c *vectorConfig) { c.channelConfig = 3 }, want: ErrUnsupportedProfile},
		{name: "960 样本帧", edit: func(c *vectorConfig) { c.gaspecificFlags = 4 }, want: ErrUnsupportedProfile},
		{name: "core coder 延迟", edit: func(c *vectorConfig) { c.gaspecificFlags = 2 }, want: ErrUnsupportedProfile},
		{name: "GASpecific 扩展", edit: func(c *vectorConfig) { c.gaspecificFlags = 1 }, want: ErrUnsupportedProfile},
		{name: "保留采样率索引", edit: func(c *vectorConfig) { c.sampleRateIndex = 13 }, want: ErrMalformed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config := defaultVectorConfig()
			tc.edit(&config)
			_, err := NewParser().ParseAudioMuxElement(buildElement(config, []byte{1}))
			if !errors.Is(err, tc.want) {
				t.Fatalf("错误=%v，期望 errors.Is(_, %v)", err, tc.want)
			}
		})
	}
}

// TestRejectsMalformedElements 验证截断、虚报长度、尾随数据与非零对齐填充均被拒绝。
func TestRejectsMalformedElements(t *testing.T) {
	parser := NewParser()
	for _, input := range [][]byte{nil, {0x20}} {
		if _, err := parser.ParseAudioMuxElement(input); !errors.Is(err, ErrMalformed) {
			t.Fatalf("截断输入 %x 错误=%v，期望 ErrMalformed", input, err)
		}
	}
	valid := buildElement(defaultVectorConfig(), []byte{1, 2, 3, 4, 5})
	valid[len(valid)-1] |= 1
	if _, err := NewParser().ParseAudioMuxElement(valid); !errors.Is(err, ErrMalformed) {
		t.Fatalf("非零尾填充错误=%v，期望 ErrMalformed", err)
	}

	configElement := buildElement(defaultVectorConfig(), []byte{1, 2, 3, 4, 5})
	if _, err := parser.ParseAudioMuxElement(configElement); err != nil {
		t.Fatal(err)
	}
	for _, input := range [][]byte{{0xff, 0x00}, {0x82, 0x80, 0x81, 0x01, 0x82, 0x02, 0x80, 0x00}} {
		if _, err := parser.ParseAudioMuxElement(input); !errors.Is(err, ErrMalformed) {
			t.Fatalf("畸形 payload %x 错误=%v，期望 ErrMalformed", input, err)
		}
	}
}

// TestConfigCanChange 验证流内新 StreamMuxConfig 会替换之前缓存的 AAC 配置。
func TestConfigCanChange(t *testing.T) {
	parser := NewParser()
	if _, err := parser.ParseAudioMuxElement(buildElement(defaultVectorConfig(), []byte{1})); err != nil {
		t.Fatal(err)
	}
	stereo := defaultVectorConfig()
	stereo.sampleRateIndex = 4
	stereo.channelConfig = 2
	if _, err := parser.ParseAudioMuxElement(buildElement(stereo, []byte{2})); err != nil {
		t.Fatal(err)
	}
	unit, err := parser.ParseAudioMuxElement([]byte{0x82, 0x80, 0x81, 0x01, 0x82, 0x02, 0x80})
	if err != nil {
		t.Fatal(err)
	}
	if unit.Config != (StreamConfig{SampleRate: 44100, Channels: 2, FrameSamples: 1024}) {
		t.Fatalf("新配置未跨帧生效: %+v", unit.Config)
	}
}

// TestFailedConfigDoesNotReplaceState 验证坏配置不会覆盖先前有效的跨帧配置。
func TestFailedConfigDoesNotReplaceState(t *testing.T) {
	parser := NewParser()
	valid := buildElement(defaultVectorConfig(), []byte{1, 2, 3, 4, 5})
	if _, err := parser.ParseAudioMuxElement(valid); err != nil {
		t.Fatal(err)
	}
	badConfig := defaultVectorConfig()
	badConfig.channelConfig = 3
	if _, err := parser.ParseAudioMuxElement(buildElement(badConfig, []byte{6})); !errors.Is(err, ErrUnsupportedProfile) {
		t.Fatalf("错误配置未被拒绝: %v", err)
	}
	continued, err := parser.ParseAudioMuxElement([]byte{0x82, 0x80, 0x81, 0x01, 0x82, 0x02, 0x80})
	if err != nil {
		t.Fatal(err)
	}
	if continued.Config.SampleRate != 24000 || !bytes.Equal(continued.Data, []byte{1, 2, 3, 4, 5}) {
		t.Fatalf("失败配置污染旧状态: %+v AU=%x", continued.Config, continued.Data)
	}
}

// TestIndependentReferenceAudio 验证 FFmpeg AAC-LC 编码的 CC0 人声音频可解封装并还原为可听样本。
func TestIndependentReferenceAudio(t *testing.T) {
	loas, err := os.ReadFile("testdata/reference.loas")
	if err != nil {
		t.Fatal(err)
	}
	var syncStream mpeg4audio.AudioSyncStream
	if err := syncStream.Unmarshal(loas); err != nil {
		t.Fatalf("读取独立 LOAS 样本: %v", err)
	}
	if len(syncStream.AudioMuxElements) < 50 {
		t.Fatalf("参考流只有 %d 个 LATM 元素", len(syncStream.AudioMuxElements))
	}

	parser := NewParser()
	var decoder *aac.Decoder
	var decoded []int16
	for i, element := range syncStream.AudioMuxElements {
		unit, err := parser.ParseAudioMuxElement(element)
		if err != nil {
			t.Fatalf("解封装参考流第 %d 个元素: %v", i, err)
		}
		if unit.Config != (StreamConfig{SampleRate: 44100, Channels: 1, FrameSamples: 1024}) {
			t.Fatalf("参考流配置异常: %+v", unit.Config)
		}
		if decoder == nil {
			decoder, err = aac.NewDecoder(unit.ASC)
			if err != nil {
				t.Fatal(err)
			}
		} else if !bytes.Equal(unit.ASC, parser.asc) {
			t.Fatalf("第 %d 个元素 ASC 与流配置不一致", i)
		}
		frame := make([]int16, unit.Config.FrameSamples*unit.Config.Channels)
		written, err := decoder.Decode(unit.Data, frame)
		if err != nil {
			t.Fatalf("AAC 解码参考流第 %d 帧: %v", i, err)
		}
		decoded = append(decoded, frame[:written*unit.Config.Channels]...)
	}

	wav, err := os.ReadFile("testdata/reference.wav")
	if err != nil {
		t.Fatal(err)
	}
	rate, channels, reference, err := parsePCM16WAV(wav)
	if err != nil {
		t.Fatal(err)
	}
	if rate != 44100 || channels != 1 || len(decoded) < len(reference)*9/10 {
		t.Fatalf("音频样本长度/格式异常: decoded=%d reference=%d rate=%d channels=%d", len(decoded), len(reference), rate, channels)
	}
	ratio := rms(decoded) / rms(reference)
	t.Logf("独立参考音频：LATM 元素=%d，解码样本=%d，参考样本=%d，RMS 比值=%.3f", len(syncStream.AudioMuxElements), len(decoded), len(reference), ratio)
	if ratio < 0.5 || ratio > 1.5 {
		t.Fatalf("解封装后音频能量与 CC0 参考 PCM 不符: ratio=%.3f", ratio)
	}
}

// defaultVectorConfig 返回单节目、单层、24000 Hz 单声道 AAC-LC 的 LATM 向量配置。
func defaultVectorConfig() vectorConfig {
	return vectorConfig{
		allStreamsSameTimeFraming: true,
		objectType:                2,
		sampleRateIndex:           6,
		channelConfig:             1,
		bufferFullness:            255,
	}
}

// vectorConfig 描述测试位流生成器使用的 StreamMuxConfig 字段。
type vectorConfig struct {
	audioMuxVersion           int  // audioMuxVersion 字段值。
	allStreamsSameTimeFraming bool // 是否按相同时间戳排列所有流。
	numSubFrames              int  // 每个 AudioMuxElement 的额外子帧数。
	numPrograms               int  // StreamMuxConfig 的额外节目数。
	numLayers                 int  // 首个节目的额外层数。
	objectType                int  // AudioSpecificConfig 的音频对象类型。
	sampleRateIndex           int  // AAC 采样率索引。
	channelConfig             int  // AAC 声道配置索引。
	gaspecificFlags           int  // frameLengthFlag、dependsOnCoreCoder 和 extensionFlag。
	syncExtension             bool // 是否追加 HE-AAC/SBR 同步扩展。
	frameLengthType           int  // LATM 帧长度类型。
	bufferFullness            int  // LATM 缓冲区满度字段。
	otherDataPresent          bool // 是否声明未实现的 otherData。
	crcCheckPresent           bool // 是否声明未实现的 CRC。
}

// buildElement 按 LATM bit syntax 生成带完整配置的单 access unit 测试元素。
func buildElement(config vectorConfig, accessUnit []byte) []byte {
	writer := bitWriter{}
	writer.write(0, 1)
	writer.write(uint64(config.audioMuxVersion), 1)
	writer.write(boolValue(config.allStreamsSameTimeFraming), 1)
	writer.write(uint64(config.numSubFrames), 6)
	writer.write(uint64(config.numPrograms), 4)
	writer.write(uint64(config.numLayers), 3)
	writer.write(uint64(config.objectType), 5)
	writer.write(uint64(config.sampleRateIndex), 4)
	writer.write(uint64(config.channelConfig), 4)
	writer.write(uint64(config.gaspecificFlags), 3)
	if config.syncExtension {
		writer.write(0x2b7, 11)
		writer.write(5, 5)
		writer.write(1, 1)
		writer.write(4, 4)
	}
	writer.write(uint64(config.frameLengthType), 3)
	writer.write(uint64(config.bufferFullness), 8)
	writer.write(boolValue(config.otherDataPresent), 1)
	writer.write(boolValue(config.crcCheckPresent), 1)
	for length := len(accessUnit); length >= 255; length -= 255 {
		writer.write(255, 8)
	}
	writer.write(uint64(len(accessUnit)%255), 8)
	for _, value := range accessUnit {
		writer.write(uint64(value), 8)
	}
	writer.align()
	return writer.data
}

// bitWriter 按 LATM 网络位序拼接测试位字段。
type bitWriter struct {
	data []byte // 已拼接的测试字节。
	bits int    // 当前有效位数。
}

// write 将整数的低 n 位从高位到低位追加到测试向量。
func (w *bitWriter) write(value uint64, n int) {
	for i := n - 1; i >= 0; i-- {
		if w.bits%8 == 0 {
			w.data = append(w.data, 0)
		}
		if value&(1<<uint(i)) != 0 {
			w.data[len(w.data)-1] |= 1 << uint(7-w.bits%8)
		}
		w.bits++
	}
}

// align 用零位把测试向量补齐到下一个字节边界。
func (w *bitWriter) align() {
	if remainder := w.bits % 8; remainder != 0 {
		w.write(0, 8-remainder)
	}
}

// boolValue 将测试布尔开关映射为单比特数值。
func boolValue(value bool) uint64 {
	if value {
		return 1
	}
	return 0
}

// parsePCM16WAV 读取测试用标准 PCM16 WAV，并返回采样率、声道数与交织样本。
func parsePCM16WAV(data []byte) (int, int, []int16, error) {
	if len(data) < 12 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return 0, 0, nil, errors.New("不是 WAV 文件")
	}
	var sampleRate, channels, bitsPerSample, format int
	var pcm []byte
	for offset := 12; offset+8 <= len(data); {
		chunkSize := int(binary.LittleEndian.Uint32(data[offset+4 : offset+8]))
		start, end := offset+8, offset+8+chunkSize
		if chunkSize < 0 || end > len(data) {
			return 0, 0, nil, errors.New("WAV chunk 越界")
		}
		switch string(data[offset : offset+4]) {
		case "fmt ":
			if chunkSize < 16 {
				return 0, 0, nil, errors.New("WAV fmt chunk 太短")
			}
			format = int(binary.LittleEndian.Uint16(data[start : start+2]))
			channels = int(binary.LittleEndian.Uint16(data[start+2 : start+4]))
			sampleRate = int(binary.LittleEndian.Uint32(data[start+4 : start+8]))
			bitsPerSample = int(binary.LittleEndian.Uint16(data[start+14 : start+16]))
		case "data":
			pcm = data[start:end]
		}
		offset = end + chunkSize%2
	}
	if format != 1 || bitsPerSample != 16 || len(pcm)%2 != 0 {
		return 0, 0, nil, errors.New("WAV 格式不是 PCM16")
	}
	samples := make([]int16, len(pcm)/2)
	for i := range samples {
		samples[i] = int16(binary.LittleEndian.Uint16(pcm[i*2 : i*2+2]))
	}
	return sampleRate, channels, samples, nil
}

// rms 计算 int16 样本的均方根幅度。
func rms(samples []int16) float64 {
	var sum float64
	for _, sample := range samples {
		value := float64(sample)
		sum += value * value
	}
	return math.Sqrt(sum / float64(len(samples)))
}
