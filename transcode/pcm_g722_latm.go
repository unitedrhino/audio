// 文件说明：为线性 PCM、G.722、G.726 RTP 与受限 AAC-LC LATM 输入建立逐流解码和转换状态。
package transcode

import (
	"bytes"
	"fmt"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
	"github.com/unitedrhino/audio/aac"
	"github.com/unitedrhino/audio/g722"
	"github.com/unitedrhino/audio/g726"
	"github.com/unitedrhino/audio/latm"
	"github.com/unitedrhino/audio/opus"
	"github.com/unitedrhino/audio/pcm"
	"github.com/unitedrhino/audio/resample"
)

// initPCMInput 校验线性 PCM 参数并把归一化解码结果接入输出采样器。
func (s *Stream) initPCMInput() error {
	if s.cfg.InputSampleRate <= 0 {
		return fmt.Errorf("audio/transcode: PCM 输入采样率必须为正数")
	}
	if err := s.cfg.PCMFormat.Validate(); err != nil {
		return fmt.Errorf("audio/transcode: PCM 输入格式无效: %w", err)
	}
	s.inputRate = s.cfg.InputSampleRate
	s.inputSampleRate = s.inputRate
	if err := s.initPCMResampler(s.cfg.PCMFormat.Channels); err != nil {
		return err
	}
	decoder, err := pcm.NewDecoder(s.cfg.PCMFormat, s.resampler)
	if err != nil {
		return fmt.Errorf("audio/transcode: 创建 PCM 解码器失败: %w", err)
	}
	s.pcmDecoder = decoder
	return nil
}

// initG722Input 保留 8 kHz RTP 时间戳时钟，并把 G.722 解码出的 16 kHz PCM 送入重采样器。
func (s *Stream) initG722Input() error {
	s.inputRate = g722.RTPClockRate
	s.inputSampleRate = g722.SampleRate
	if err := s.initPCMResampler(g722.Channels); err != nil {
		return err
	}
	decoder, err := g722.NewDecoder(s.resampler)
	if err != nil {
		return fmt.Errorf("audio/transcode: 创建 G.722 解码器失败: %w", err)
	}
	s.g722Decoder = decoder
	return nil
}

// initG726Input 仅按 RFC 3551 G726-32 RTP 位序解码，并按 8 kHz 样本时钟推进时间线。
func (s *Stream) initG726Input() error {
	s.inputRate = g726.RTPClockRate
	s.inputSampleRate = g726.SampleRate
	if err := s.initPCMResampler(g726.Channels); err != nil {
		return err
	}
	decoder, err := g726.NewDecoder(g726.PackingRTP, s.resampler)
	if err != nil {
		return fmt.Errorf("audio/transcode: 创建 RTP G.726-32 解码器失败: %w", err)
	}
	s.g726Decoder = decoder
	return nil
}

// initPCMResampler 按源声道和目标编码配置创建重采样及输出编码器。
func (s *Stream) initPCMResampler(inputChannels int) error {
	switch s.cfg.Output {
	case CodecAAC:
		s.outputRate = s.cfg.AACSampleRate
		s.outChannels = s.cfg.AACChannels
		if err := s.initAACEncoder(); err != nil {
			return err
		}
	case CodecOpus:
		s.outputRate = OpusSampleRate
		s.outChannels = s.cfg.OpusChannels
		encoder, err := opus.NewEncoder(opus.EncoderConfig{
			SampleRate:      OpusSampleRate,
			Channels:        s.cfg.OpusChannels,
			Bitrate:         s.cfg.OpusBitrate,
			FrameDurationMs: frameDurationMs,
		})
		if err != nil {
			return fmt.Errorf("audio/transcode: 创建纯 Go Opus 编码器失败: %w", err)
		}
		s.opusEncoder = encoder
		s.packet = make([]byte, 1276)
	case CodecPCMA, CodecPCMU:
		law, err := codecLaw(s.cfg.Output)
		if err != nil {
			return err
		}
		if err := s.initG711Output(law); err != nil {
			return err
		}
		return nil
	default:
		return fmt.Errorf("%w: %s → %s", ErrUnsupportedConversion, s.cfg.Input, s.cfg.Output)
	}
	resampler, err := resample.New(s.inputSampleRate, s.outputRate, inputChannels, s.outChannels, &s.stage)
	if err != nil {
		return fmt.Errorf("audio/transcode: 创建 %s 重采样器失败: %w", s.cfg.Input, err)
	}
	s.resampler = resampler
	return nil
}

// initLATMToAAC 创建 LATM 解封装、AAC-LC 解码与 AAC-LC 重编码状态。
func (s *Stream) initLATMToAAC() error {
	return s.initAACInput(CodecAAC)
}

// initLATMToOpus 创建 LATM 解封装、AAC-LC 解码与 Opus 编码状态。
func (s *Stream) initLATMToOpus() error {
	return s.initAACInput(CodecOpus)
}

// initLATMToG711 创建 LATM 解封装、AAC-LC 解码与 G.711 编码状态。
func (s *Stream) initLATMToG711() error {
	return s.initAACInputG711()
}

// initAACToG711 建立 ASC 解析、AAC 解码与 G.711 编码状态。
func (s *Stream) initAACToG711() error {
	return s.initAACInputG711()
}

// initAACInputG711 按 ASC 建立 AAC 输入解码并把解码 PCM 重采样到 8kHz
// 单声道 G.711；输入采样时钟取 ASC 声明的采样率。
func (s *Stream) initAACInputG711() error {
	decoder, err := aac.NewDecoder(s.cfg.ASC)
	if err != nil {
		return fmt.Errorf("audio/transcode: 创建 AAC 解码器失败: %w", err)
	}
	s.aacDecoder = decoder
	s.inputRate = decoder.SampleRate()
	s.inputSampleRate = decoder.SampleRate()
	law, err := codecLaw(s.cfg.Output)
	if err != nil {
		return err
	}
	if err := s.initG711Output(law); err != nil {
		return err
	}
	s.decodePCM = make([]int16, AACFrameSamples*decoder.Channels())
	if s.cfg.Input == CodecLATM {
		return s.initLATMParser()
	}
	return nil
}

// initAACInput 按 ASC 建立 AAC 输入解码和指定目标编码状态。
func (s *Stream) initAACInput(output Codec) error {
	decoder, err := aac.NewDecoder(s.cfg.ASC)
	if err != nil {
		return fmt.Errorf("audio/transcode: 创建 AAC 解码器失败: %w", err)
	}
	s.aacDecoder = decoder
	s.inputRate = decoder.SampleRate()
	s.inputSampleRate = decoder.SampleRate()
	if output == CodecAAC {
		s.outputRate = s.cfg.AACSampleRate
		s.outChannels = s.cfg.AACChannels
		if err := s.initAACEncoder(); err != nil {
			return err
		}
	} else {
		s.outputRate = OpusSampleRate
		s.outChannels = s.cfg.OpusChannels
		s.opusEncoder, err = opus.NewEncoder(opus.EncoderConfig{
			SampleRate:      OpusSampleRate,
			Channels:        s.cfg.OpusChannels,
			Bitrate:         s.cfg.OpusBitrate,
			FrameDurationMs: frameDurationMs,
		})
		if err != nil {
			return fmt.Errorf("audio/transcode: 创建纯 Go Opus 编码器失败: %w", err)
		}
		s.packet = make([]byte, 1276)
	}
	s.resampler, err = resample.New(decoder.SampleRate(), s.outputRate, decoder.Channels(), s.outChannels, &s.stage)
	if err != nil {
		return fmt.Errorf("audio/transcode: 创建 AAC 输入重采样器失败: %w", err)
	}
	s.decodePCM = make([]int16, AACFrameSamples*decoder.Channels())
	if s.cfg.Input == CodecLATM {
		return s.initLATMParser()
	}
	return nil
}

// initLATMParser 以 ASC 中已验证的 AAC-LC 单流配置初始化 LATM 跨元素解析状态。
func (s *Stream) initLATMParser() error {
	config, err := aac.ParseASC(s.cfg.ASC)
	if err != nil {
		return fmt.Errorf("audio/transcode: LATM ASC 无效: %w", err)
	}
	asc := &mpeg4audio.AudioSpecificConfig{
		Type:         mpeg4audio.ObjectTypeAACLC,
		SampleRate:   config.SampleRate,
		ChannelCount: config.Channels,
	}
	muxConfig := &mpeg4audio.StreamMuxConfig{
		Programs: []*mpeg4audio.StreamMuxConfigProgram{{
			Layers: []*mpeg4audio.StreamMuxConfigLayer{{AudioSpecificConfig: asc, FrameLengthType: 0}},
		}},
	}
	seed, err := (mpeg4audio.AudioMuxElement{
		MuxConfigPresent: true,
		StreamMuxConfig:  muxConfig,
		Payloads:         [][][][]byte{{{{0}}}},
	}).Marshal()
	if err != nil {
		return fmt.Errorf("audio/transcode: 创建 LATM 初始配置失败: %w", err)
	}
	s.latmParser = latm.NewParser()
	unit, err := s.latmParser.ParseAudioMuxElement(seed)
	if err != nil {
		return fmt.Errorf("audio/transcode: 验证 LATM 初始配置失败: %w", err)
	}
	if !bytes.Equal(unit.ASC, s.cfg.ASC) {
		return fmt.Errorf("audio/transcode: LATM 初始 ASC 不匹配")
	}
	return nil
}
