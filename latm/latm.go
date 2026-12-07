// 文件说明：严格解封装单 AAC-LC 音轨 LATM AudioMuxElement，输出 ASC 与原始 access unit。
package latm

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
	"github.com/unitedrhino/audio/aac"
)

// FrameSamples 是本包接受的 AAC-LC access unit 每声道样本数。
const FrameSamples = aac.FrameSamples

// 错误集区分损坏输入、不支持的 LATM/AAC 配置与缺失的跨帧状态。
var (
	// ErrMalformed 表示 AudioMuxElement 截断、字段越界或填充不合法。
	ErrMalformed = errors.New("latm: 非法 AudioMuxElement")
	// ErrUnsupported 表示输入使用了本包未实现的 LATM 结构。
	ErrUnsupported = errors.New("latm: 不支持的 LATM 结构")
	// ErrUnsupportedProfile 表示输入不是本包限定的 AAC-LC 单/双声道配置。
	ErrUnsupportedProfile = errors.New("latm: 不支持的 AAC 配置")
	// ErrMissingConfig 表示 useSameStreamMux 引用了尚未收到的配置。
	ErrMissingConfig = errors.New("latm: 缺少 StreamMuxConfig")
)

// StreamConfig 描述从 LATM 配置解析出的 AAC-LC 参数。
type StreamConfig struct {
	// SampleRate 是 AAC 采样率，单位为 Hz。
	SampleRate int
	// Channels 是交织 PCM 的声道数。
	Channels int
	// FrameSamples 是每个 access unit 每声道的样本数。
	FrameSamples int
}

// AccessUnit 携带用于初始化 AAC 解码器的 ASC 与一个原始 AAC access unit。
type AccessUnit struct {
	// ASC 是 AudioSpecificConfig；本包只输出标准 2 字节 AAC-LC ASC。
	ASC []byte
	// Data 是不含 LATM、LOAS 或 RTP 头的 AAC raw_data_block。
	Data []byte
	// Config 是 ASC 中的采样率、声道数与每帧样本数。
	Config StreamConfig
}

// Parser 保存 LATM 的跨元素 StreamMuxConfig；每条流应独立使用一个实例，非并发安全。
type Parser struct {
	streamMuxConfig *mpeg4audio.StreamMuxConfig
	asc             []byte
	config          StreamConfig
}

// NewParser 创建一个尚未接收 StreamMuxConfig 的 LATM 解析器。
func NewParser() *Parser {
	return &Parser{}
}

// ParseAudioMuxElement 解封装一个带 useSameStreamMux 位的 AudioMuxElement。
// 输入不含 LOAS 同步头、LOAS 长度字段或 RTP 头；每个元素必须恰含一个 AAC-LC access unit。
func (p *Parser) ParseAudioMuxElement(element []byte) (AccessUnit, error) {
	if p == nil {
		return AccessUnit{}, fmt.Errorf("%w: nil Parser", ErrMalformed)
	}
	if len(element) == 0 {
		return AccessUnit{}, fmt.Errorf("%w: 空输入", ErrMalformed)
	}

	header, err := inspectAudioMuxElement(element, p.streamMuxConfig != nil, p.config)
	if err != nil {
		return AccessUnit{}, err
	}

	muxElement := &mpeg4audio.AudioMuxElement{MuxConfigPresent: true}
	if header.useSameStreamMux {
		muxElement.StreamMuxConfig = p.streamMuxConfig
	}
	if err := muxElement.Unmarshal(element); err != nil {
		return AccessUnit{}, fmt.Errorf("%w: mediacommon 解码 LATM 元素失败: %v", ErrMalformed, err)
	}
	if err := validateDecodedElement(muxElement, header); err != nil {
		return AccessUnit{}, err
	}

	if !header.useSameStreamMux {
		p.streamMuxConfig = muxElement.StreamMuxConfig
		p.asc = append(p.asc[:0], header.asc...)
		p.config = header.config
	}
	return AccessUnit{
		ASC:    append([]byte(nil), p.asc...),
		Data:   append([]byte(nil), muxElement.Payloads[0][0][0]...),
		Config: p.config,
	}, nil
}

// Reset 丢弃缓存的 StreamMuxConfig；丢包后调用它，直到收到新配置前拒绝复用旧状态。
func (p *Parser) Reset() {
	if p == nil {
		return
	}
	p.streamMuxConfig = nil
	p.asc = nil
	p.config = StreamConfig{}
}

// elementHeader 是严格预检后用于校验依赖解析结果的配置摘要。
type elementHeader struct {
	useSameStreamMux bool
	asc              []byte
	config           StreamConfig
}

// inspectAudioMuxElement 严格预检 LATM 子集并确认 payload 长度、结尾填充和 AAC 配置。
func inspectAudioMuxElement(element []byte, haveConfig bool, cachedConfig StreamConfig) (elementHeader, error) {
	reader := bitReader{data: element}
	useSame, err := reader.read(1)
	if err != nil {
		return elementHeader{}, err
	}
	header := elementHeader{useSameStreamMux: useSame != 0}
	if header.useSameStreamMux {
		if !haveConfig {
			return elementHeader{}, ErrMissingConfig
		}
		header.config = cachedConfig
	} else {
		if err := inspectStreamMuxConfig(&reader, &header); err != nil {
			return elementHeader{}, err
		}
	}

	var payloadBytes uint64
	for {
		part, err := reader.read(8)
		if err != nil {
			return elementHeader{}, err
		}
		payloadBytes += part
		if payloadBytes > uint64(reader.remaining()/8) {
			return elementHeader{}, fmt.Errorf("%w: 声明的 payload 长度超出元素", ErrMalformed)
		}
		if part != 255 {
			break
		}
	}
	if payloadBytes == 0 {
		return elementHeader{}, fmt.Errorf("%w: 空 AAC access unit", ErrMalformed)
	}
	if err := reader.skip(payloadBytes * 8); err != nil {
		return elementHeader{}, err
	}
	paddingBits := reader.remaining()
	if paddingBits > 7 {
		return elementHeader{}, fmt.Errorf("%w: access unit 后存在多余数据", ErrMalformed)
	}
	padding, err := reader.read(paddingBits)
	if err != nil {
		return elementHeader{}, err
	}
	if padding != 0 {
		return elementHeader{}, fmt.Errorf("%w: 结尾填充必须为零", ErrMalformed)
	}
	return header, nil
}

// inspectStreamMuxConfig 只接受单节目、单层、单子帧的 AAC-LC version-0 配置。
func inspectStreamMuxConfig(reader *bitReader, header *elementHeader) error {
	version, err := reader.read(1)
	if err != nil {
		return err
	}
	if version != 0 {
		return fmt.Errorf("%w: audioMuxVersion=%d", ErrUnsupported, version)
	}
	allSameTimeFraming, err := reader.read(1)
	if err != nil {
		return err
	}
	if allSameTimeFraming != 1 {
		return fmt.Errorf("%w: allStreamsSameTimeFraming=0", ErrUnsupported)
	}
	subFrames, err := reader.read(6)
	if err != nil {
		return err
	}
	if subFrames != 0 {
		return fmt.Errorf("%w: numSubFrames=%d", ErrUnsupported, subFrames)
	}
	programs, err := reader.read(4)
	if err != nil {
		return err
	}
	if programs != 0 {
		return fmt.Errorf("%w: 多节目 numProgram=%d", ErrUnsupported, programs)
	}
	layers, err := reader.read(3)
	if err != nil {
		return err
	}
	if layers != 0 {
		return fmt.Errorf("%w: 多层 numLayer=%d", ErrUnsupported, layers)
	}

	ascStart := reader.position
	objectType, err := reader.read(5)
	if err != nil {
		return err
	}
	if objectType == 5 || objectType == 29 {
		return fmt.Errorf("%w: HE-AAC object_type=%d", ErrUnsupportedProfile, objectType)
	}
	if objectType != 2 {
		return fmt.Errorf("%w: object_type=%d，仅支持 AAC-LC", ErrUnsupportedProfile, objectType)
	}
	sampleRateIndex, err := reader.read(4)
	if err != nil {
		return err
	}
	if sampleRateIndex == 15 {
		return fmt.Errorf("%w: ASC 显式采样率", ErrUnsupportedProfile)
	}
	if sampleRateIndex > 12 {
		return fmt.Errorf("%w: 保留采样率索引 %d", ErrMalformed, sampleRateIndex)
	}
	channelConfig, err := reader.read(4)
	if err != nil {
		return err
	}
	if channelConfig != 1 && channelConfig != 2 {
		return fmt.Errorf("%w: channel_configuration=%d", ErrUnsupportedProfile, channelConfig)
	}
	frameLengthFlag, err := reader.read(1)
	if err != nil {
		return err
	}
	dependsOnCoreCoder, err := reader.read(1)
	if err != nil {
		return err
	}
	if dependsOnCoreCoder != 0 {
		return fmt.Errorf("%w: dependsOnCoreCoder=1", ErrUnsupportedProfile)
	}
	extensionFlag, err := reader.read(1)
	if err != nil {
		return err
	}
	if frameLengthFlag != 0 || extensionFlag != 0 {
		return fmt.Errorf("%w: GASpecificConfig 使用非 1024 样本或扩展配置", ErrUnsupportedProfile)
	}
	if extension, err := reader.peek(11); err == nil && extension == 0x2b7 {
		return fmt.Errorf("%w: AAC sync extension 宣告 HE-AAC/SBR", ErrUnsupportedProfile)
	}
	asc := copyBits(reader.data, ascStart, 16)
	aacConfig, err := aac.ParseASC(asc)
	if err != nil {
		return fmt.Errorf("%w: ASC 解析失败: %v", ErrUnsupportedProfile, err)
	}
	header.asc = asc
	header.config = StreamConfig{
		SampleRate:   aacConfig.SampleRate,
		Channels:     aacConfig.Channels,
		FrameSamples: aacConfig.FrameSamples,
	}

	frameLengthType, err := reader.read(3)
	if err != nil {
		return err
	}
	if frameLengthType != 0 {
		return fmt.Errorf("%w: frameLengthType=%d", ErrUnsupported, frameLengthType)
	}
	if _, err := reader.read(8); err != nil {
		return err
	}
	otherDataPresent, err := reader.read(1)
	if err != nil {
		return err
	}
	if otherDataPresent != 0 {
		return fmt.Errorf("%w: otherDataPresent=1", ErrUnsupported)
	}
	crcCheckPresent, err := reader.read(1)
	if err != nil {
		return err
	}
	if crcCheckPresent != 0 {
		return fmt.Errorf("%w: crcCheckPresent=1", ErrUnsupported)
	}
	return nil
}

// validateDecodedElement 确认 mediacommon 的 payload 解码结果与严格预检结构一致。
func validateDecodedElement(element *mpeg4audio.AudioMuxElement, header elementHeader) error {
	if element.UseSameStreamMux != header.useSameStreamMux || element.StreamMuxConfig == nil {
		return fmt.Errorf("%w: LATM 配置状态不一致", ErrMalformed)
	}
	config := element.StreamMuxConfig
	if config.NumSubFrames != 0 || len(config.Programs) != 1 || len(config.Programs[0].Layers) != 1 ||
		config.OtherDataPresent || config.CRCCheckPresent {
		return fmt.Errorf("%w: 解码出的 StreamMuxConfig 超出允许范围", ErrUnsupported)
	}
	layer := config.Programs[0].Layers[0]
	if layer.FrameLengthType != 0 || layer.AudioSpecificConfig == nil || len(element.Payloads) != 1 ||
		len(element.Payloads[0]) != 1 || len(element.Payloads[0][0]) != 1 {
		return fmt.Errorf("%w: 解码出的 LATM payload 结构不匹配", ErrUnsupported)
	}
	audioConfig := layer.AudioSpecificConfig
	if int(audioConfig.Type) != 2 || audioConfig.ExtensionType != 0 || audioConfig.FrameLengthFlag ||
		audioConfig.DependsOnCoreCoder || audioConfig.SampleRate != header.config.SampleRate ||
		int(audioConfig.ChannelConfig) != header.config.Channels {
		return fmt.Errorf("%w: 解码出的 ASC 与预检配置不一致", ErrUnsupportedProfile)
	}
	decodedASC, err := audioConfig.Marshal()
	if err != nil {
		return fmt.Errorf("%w: 重建 ASC 失败: %v", ErrMalformed, err)
	}
	if !header.useSameStreamMux && !bytes.Equal(decodedASC, header.asc) {
		return fmt.Errorf("%w: mediacommon ASC 与预检结果不一致", ErrMalformed)
	}
	return nil
}

// bitReader 按网络位序读取 LATM 的比特字段。
type bitReader struct {
	data     []byte
	position int
}

// read 从当前位偏移读取 n 位并推进游标。
func (r *bitReader) read(n int) (uint64, error) {
	if n < 0 || n > 64 || n > r.remaining() {
		return 0, fmt.Errorf("%w: 读取 %d 位时输入截断", ErrMalformed, n)
	}
	var value uint64
	for range n {
		bit := (r.data[r.position/8] >> (7 - uint(r.position%8))) & 1
		value = value<<1 | uint64(bit)
		r.position++
	}
	return value, nil
}

// peek 从当前位偏移查看 n 位但不推进游标。
func (r *bitReader) peek(n int) (uint64, error) {
	position := r.position
	value, err := r.read(n)
	r.position = position
	return value, err
}

// skip 跳过 n 位，拒绝越过输入尾部。
func (r *bitReader) skip(n uint64) error {
	if n > uint64(r.remaining()) {
		return fmt.Errorf("%w: 跳过 payload 时输入截断", ErrMalformed)
	}
	r.position += int(n)
	return nil
}

// remaining 返回当前位偏移之后的剩余位数。
func (r *bitReader) remaining() int {
	return len(r.data)*8 - r.position
}

// copyBits 将指定区间按高位优先复制到从字节边界开始的新切片。
func copyBits(data []byte, start, count int) []byte {
	out := make([]byte, (count+7)/8)
	for i := range count {
		bit := (data[(start+i)/8] >> (7 - uint((start+i)%8))) & 1
		out[i/8] |= bit << (7 - uint(i%8))
	}
	return out
}
