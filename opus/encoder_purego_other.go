//go:build !linux

// encoder_purego_other.go 为非 linux 平台的 purego 编码轨占位（TASK-151 W14 前置）：
// purego dlopen 轨仅承诺 linux 生产部署（aisvr 服务端），非 linux 构建下本占位
// 保证 opuscodec 包可编译，NewPuregoEncoder 返回显式错误（含平台说明），不做
// 静默降级。包内 CELT 版 NewEncoder（go-opus 纯 Go）不受影响。
package opus

import "fmt"

// NewPuregoEncoder 非 linux 构建下的占位实现：purego dlopen libopus 轨仅在
// linux 构建可用，其他平台返回显式错误。16k 编码在非 linux 构建下无可用轨
// （宁可不服务也不降级 CELT），生产部署按 linux 处理。
func NewPuregoEncoder(cfg EncoderConfig) (*PuregoEncoder, error) {
	return nil, fmt.Errorf("opuscodec: purego libopus 编码轨仅支持 linux 构建（当前平台不支持），16k 编码请部署 linux 并安装系统 libopus")
}

// PuregoEncoder 非 linux 构建下的空类型占位，仅为签名完整性存在。
type PuregoEncoder struct{}

// SamplesPerFrame 非 linux 占位，不可达（NewPuregoEncoder 恒失败）。
func (e *PuregoEncoder) SamplesPerFrame() int { return 0 }

// PreSkip 非 linux 占位，不可达（NewPuregoEncoder 恒失败）。
func (e *PuregoEncoder) PreSkip() int { return 0 }

// Encode 非 linux 占位，不可达（NewPuregoEncoder 恒失败）。
func (e *PuregoEncoder) Encode(pcm []int16, out []byte) (int, error) {
	return 0, fmt.Errorf("opuscodec: purego libopus 编码轨仅支持 linux 构建")
}

// Reset 非 linux 占位，不可达（NewPuregoEncoder 恒失败）。
func (e *PuregoEncoder) Reset() {}

// Close 非 linux 占位，不可达（NewPuregoEncoder 恒失败）。
func (e *PuregoEncoder) Close() {}
