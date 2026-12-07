// github.com/unitedrhino/audio：从 gitee.com/unitedrhino/share 的 share/audio
// 目录独立出来的纯 Go 音频编解码模块（G.711/G.722/G.726/LPCM/Opus/AAC-LC/LATM、
// 重采样与逐流转码）。依赖保持最小：Opus 内核为随仓库分发的 go-opus 固定副本
// （internal/goopus，禁用 replace，依赖 tphakala/simd），AAC 走 waxflow，
// LATM 解封装复用 mediacommon，16k Opus 编码轨经 purego 动态加载系统 libopus
// （仅 linux，可选运行依赖），无 FFmpeg/FFmpeg 运行库依赖。
module github.com/unitedrhino/audio

go 1.27.0

require (
	github.com/bluenviron/mediacommon/v2 v2.9.6
	github.com/colespringer/waxflow v0.0.0-20261128210003-689f5a78b526
	github.com/ebitengine/purego v0.10.1
	github.com/tphakala/simd v1.14.0
)

require golang.org/x/sys v0.49.0 // indirect
