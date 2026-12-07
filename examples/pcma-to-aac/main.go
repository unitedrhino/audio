// Package main 演示 github.com/unitedrhino/audio 的 G.711 A 律（PCMA）→ AAC-LC
// 最小转码闭环：生成 1 秒 8 kHz 单声道正弦波，按 20 ms 帧编码为 PCMA RTP 负载
// （与摄像头上行 RTP 音频一致的形态），经 transcode.Stream 逐帧转为 AAC-LC
// access unit，再解码回 PCM 校验能量非静音。全程纯 Go，无 FFmpeg 运行依赖。
//
// 运行：go run ./examples/pcma-to-aac
package main

import (
	"fmt"
	"math"
	"os"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/g711"
	"github.com/unitedrhino/audio/aac"
	"github.com/unitedrhino/audio/transcode"
)

const (
	// sampleRate 是 PCMA 输入的固定采样率。
	sampleRate = 8000
	// frameMs 是每帧时长；160 字节 PCMA = 20 ms，与 RTP 打包惯例一致。
	frameMs = 20
	// framesTotal 是示例总帧数（1 秒）。
	framesTotal = 50
	// sineHz 是测试正弦波频率。
	sineHz = 440
	// sineAmp 是测试正弦波幅度。
	sineAmp = 12000
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// run 执行 PCMA→AAC 转码闭环：生成并编码输入帧、逐帧转码、解码校验并打印统计。
func run() error {
	stream, err := transcode.New(transcode.Config{
		Input:      transcode.CodecPCMA,
		Output:     transcode.CodecAAC,
		AACBitrate: 32000,
	})
	if err != nil {
		return fmt.Errorf("创建转码流: %w", err)
	}
	asc := stream.AudioSpecificConfig()
	fmt.Printf("ASC: % X\n", asc)

	// 生成 1 秒 440 Hz 正弦波并按 20 ms 帧编为 PCMA，与 RTP 上行一致的帧序列。
	samplesPerFrame := sampleRate * frameMs / 1000
	framesIn := make([][]byte, framesTotal)
	for i := range framesIn {
		lpcm := make([]byte, samplesPerFrame*2)
		for n := 0; n < samplesPerFrame; n++ {
			t := float64(i*samplesPerFrame+n) / float64(sampleRate)
			v := int16(math.Round(sineAmp * math.Sin(2*math.Pi*sineHz*t)))
			// mediacommon 的 Alaw 按 big-endian 读 16-bit LPCM（14-bit 内部位宽）。
			lpcm[n*2] = byte(v >> 8)
			lpcm[n*2+1] = byte(v)
		}
		payload, err := g711.Alaw(lpcm).Marshal()
		if err != nil {
			return fmt.Errorf("A 律编码第 %d 帧: %w", i, err)
		}
		framesIn[i] = payload
	}

	// 逐帧转码；48 kHz AAC 每个 access unit 包含 1024 样本，约 21.33 ms，输出还受编码器预热影响。
	var (
		aacFrames []transcode.Frame
		outBytes  int
	)
	for i, payload := range framesIn {
		out, err := stream.Push(payload, time.Duration(i)*frameMs*time.Millisecond)
		if err != nil {
			return fmt.Errorf("转码第 %d 帧: %w", i, err)
		}
		for _, f := range out {
			if f.Codec != transcode.CodecAAC {
				return fmt.Errorf("第 %d 帧输出编码为 %v，期望 AAC", i, f.Codec)
			}
			aacFrames = append(aacFrames, f)
			outBytes += len(f.Payload)
		}
	}
	tail, err := stream.Flush()
	if err != nil {
		return fmt.Errorf("flush: %w", err)
	}
	aacFrames = append(aacFrames, tail...)
	for _, f := range tail {
		outBytes += len(f.Payload)
	}

	// 解码校验：把 AAC access unit 还原为 PCM，确认能量非静音、峰值符合预期量级。
	dec, err := aac.NewDecoder(asc)
	if err != nil {
		return fmt.Errorf("创建 AAC 解码器: %w", err)
	}
	pcm := make([]int16, aac.FrameSamples*2)
	var (
		decodedSamples int
		peak           int16
	)
	for _, f := range aacFrames {
		n, err := dec.Decode(f.Payload, pcm)
		if err != nil {
			return fmt.Errorf("解码 AAC 帧: %w", err)
		}
		decodedSamples += n
		for i := 0; i < n; i++ {
			if v := pcm[i]; v > peak {
				peak = v
			}
		}
	}

	totalMs := framesTotal * frameMs
	fmt.Printf("输入: %d 帧 PCMA（%d ms）\n", framesTotal, totalMs)
	fmt.Printf("输出: %d 个 AAC access unit，共 %d 字节，码率约 %d bit/s\n",
		len(aacFrames), outBytes, outBytes*8/(totalMs/1000))
	fmt.Printf("解码回 PCM: %d 样本，峰值 %d（输入正弦幅度 %d）\n", decodedSamples, peak, sineAmp)
	if peak < sineAmp/4 {
		return fmt.Errorf("解码峰值 %d 过低，疑似静音输出", peak)
	}
	fmt.Println("PCMA → AAC 转码闭环 OK")
	return nil
}
