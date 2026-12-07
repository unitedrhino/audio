//go:build linux

// encoder_purego.go 为 16k 编码专用轨（TASK-151 W14 前置）：经 ebitengine/purego
// dlopen 系统 libopus，编译免 cgo（CGO_ENABLED=0 可构建），运行时依赖系统 libopus。
//
// 定位与背景：
//   - 迁移前的编码质量实验表明，16k 输入使用 SILK/WB 的效果优于当前 CELT 路径；
//     本包 go-opus 内核 Encoder 固定 FORCE_MODE(CELT_ONLY)，不用于 16k 编码。
//   - 本文件不设置 FORCE_MODE，让 libopus 按采样率/码率自动决策模式：16k 下即
//     SILK/WB（W12 实验 cgo 对照确认 TOC config=9/11），48k 下默认 CELT。
//   - 48k 编码继续用本包 CELT 版 NewEncoder（go-opus），两条轨按采样率分流
//     （分流点在 aisvr audio 包 go 轨编码腿）。
//   - 与 CELT 版同构的有状态语义：延迟补偿环、DC 阻隔、模式内 overlap-add 与
//     VBR 水库状态跨帧连续，同一码流的帧必须按序送入同一个 Encoder；非并发安全。
//
// purego 使用要点（照 aisvr speaker/purego_provider.go 先例）：
//   - Dlopen 按系统搜索路径解析共享库；Go 指针实参仅在调用期间有效，本轨全部
//     C 调用（create/encode/ctl）同步消费、不保留指针，符合 cgo 指针规则。
//   - opus_encoder_ctl 是 C 变参函数，purego.RegisterFunc 不支持变参签名，此处以
//     固定 arity 的 SET/GET 两个 Go 函数类型绑定同一符号地址：调用方决定传参个数
//     属合法 ABI 用法，本轨实参只有 int32 与指针，不涉及浮点寄存器。
package opus

import (
	"fmt"
	"os"
	"runtime"
	"sync"

	"github.com/ebitengine/purego"
)

// PuregoLibEnv 指定 libopus 共享库路径的环境变量名；未设置时按默认候选名
// "libopus.so.0" → "libopus.so" 依序探测（dlopen 走系统搜索路径）。显式配置
// 失败时直接报错不回退默认探测，避免部署错配被静默掩盖。
const PuregoLibEnv = "OPUS_PUREGO_LIB"

// libopus C API 的请求码与常量（摘自 opus_defines.h，libopus 全版本固定值）。
const (
	opusAppVoIP              = 2048  // OPUS_APPLICATION_VOIP：语音优化信号处理
	opusAutoBitrate          = -1000 // OPUS_AUTO：码率交由编码器按声道数自动选择
	opusSetBitrateRequest    = 4002  // OPUS_SET_BITRATE_REQUEST
	opusSetVBRRequest        = 4006  // OPUS_SET_VBR_REQUEST
	opusSetComplexityRequest = 4010  // OPUS_SET_COMPLEXITY_REQUEST
	opusSetVBRConstrRequest  = 4020  // OPUS_SET_VBR_CONSTRAINT_REQUEST
	opusGetLookaheadRequest  = 4027  // OPUS_GET_LOOKAHEAD_REQUEST
	opusResetStateRequest    = 4028  // OPUS_RESET_STATE
)

// puregoMaxComplexity 为 complexity 合法上限与缺省值（libopus 默认 10，
// 与 CELT 版 go-opus 的 defaultComplexity 对齐）。
const puregoMaxComplexity = 10

// libopus C 函数签名（经 RegisterFunc 绑定到 dlopen 符号地址）。
// 控制柄以 uintptr 持有 C 堆内存（非 Go 堆，GC 不追踪），传参处转 unsafe.Pointer。
var (
	opusEncoderCreate   func(fs int32, channels int32, application int32, errOut *int32) uintptr
	opusEncoderDestroy  func(st uintptr)
	opusEncode          func(st uintptr, pcm *int16, frameSize int32, data *byte, maxDataBytes int32) int32
	opusEncoderCtlSet   func(st uintptr, request int32, value int32) int32
	opusEncoderCtlGet   func(st uintptr, request int32, value *int32) int32
	opusEncoderGetReset func(st uintptr, request int32) int32
)

// puregoLibOnce 保证 dlopen 与符号绑定全进程只做一次；结果（句柄或错误）缓存，
// 失败后后续构造直接复用同一错误，避免每次构造重复探测。
var (
	puregoLibOnce sync.Once
	puregoLibErr  error
)

// loadOpusLib dlopen 系统 libopus 并绑定本轨所需的全部 C 符号。
//
// 探测顺序：环境变量 OPUS_PUREGO_LIB（显式指定，失败不回退）→ "libopus.so.0"
// （运行时库主版本名，发行版 libopus 包自带，ldconfig 缓存可解析）→ "libopus.so"
// （链接器名，需安装 -dev/-devel 包才存在）。顺序先 .so.0 后 .so 是因为生产
// 镜像通常只装运行时包。
func loadOpusLib() error {
	puregoLibOnce.Do(func() {
		candidates := []string{"libopus.so.0", "libopus.so"}
		if env := os.Getenv(PuregoLibEnv); env != "" {
			candidates = []string{env}
		}
		var handle uintptr
		var lastErr error
		for _, name := range candidates {
			h, err := purego.Dlopen(name, purego.RTLD_NOW|purego.RTLD_LOCAL)
			if err == nil {
				handle = h
				break
			}
			lastErr = err
		}
		if handle == 0 {
			puregoLibErr = fmt.Errorf("opuscodec: dlopen 系统 libopus 失败（探测 %v），请安装 libopus 运行时库（Debian/Ubuntu: apt install libopus0；Alpine: apk add opus）或用环境变量 %s 指定路径: %w",
				candidates, PuregoLibEnv, lastErr)
			return
		}
		for _, sym := range []struct {
			name string
			fn   any
		}{
			{"opus_encoder_create", &opusEncoderCreate},
			{"opus_encoder_destroy", &opusEncoderDestroy},
			{"opus_encode", &opusEncode},
			{"opus_encoder_ctl", &opusEncoderCtlSet},
			{"opus_encoder_ctl", &opusEncoderCtlGet},
			{"opus_encoder_ctl", &opusEncoderGetReset},
		} {
			addr, err := purego.Dlsym(handle, sym.name)
			if err != nil {
				puregoLibErr = fmt.Errorf("opuscodec: 系统 libopus 缺少符号 %s（版本过旧或非完整构建）: %w", sym.name, err)
				return
			}
			purego.RegisterFunc(sym.fn, addr)
		}
	})
	return puregoLibErr
}

// opusErrorText 把 libopus 负数错误码翻成可读描述（opus_defines.h OPUS_E 系列）。
func opusErrorText(code int32) string {
	switch code {
	case -1:
		return "OPUS_BAD_ARG（无效参数）"
	case -2:
		return "OPUS_BUFFER_TOO_SMALL（缓冲不足）"
	case -3:
		return "OPUS_INTERNAL_ERROR（内部错误）"
	case -4:
		return "OPUS_INVALID_PACKET（损坏或无效的码流）"
	case -5:
		return "OPUS_UNIMPLEMENTED（未实现/不支持）"
	case -6:
		return "OPUS_INVALID_STATE（状态异常）"
	case -7:
		return "OPUS_ALLOC_FAIL（内存分配失败）"
	default:
		return fmt.Sprintf("未知错误码 %d", code)
	}
}

// PuregoEncoder 是基于系统 libopus 的有状态编码器（16k 编码专用轨）：内部状态
// 跨帧连续，同一码流的帧必须按序送入同一个实例；非并发安全。
//
// 应用语义固定 OPUS_APPLICATION_VOIP（16k 语音输出场景）、VBR on + Constrained
// VBR（对齐 libopus 默认与本包 CELT 版码控行为）、bitrate 可配；模式不强制，
// 由 libopus 按采样率/码率自动决策（16k → SILK/WB）。
//
// 持有 C 堆内存：使用完毕应调用 Close 释放；未调用时对象被 GC 回收后 C 侧
// 内存存活至进程结束（经 SetFinalizer 兜底回收，见 NewPuregoEncoder）。
type PuregoEncoder struct {
	st      uintptr
	cfg     EncoderConfig
	samples int // 每帧每声道样本数，由 SampleRate 与 FrameDurationMs 折算
	preSkip int // 48kHz 归一的 pre-skip 样本数，供容器写 OpusHead
}

// NewPuregoEncoder 按 cfg 创建基于系统 libopus 的编码器。
//
// 参数语义与 CELT 版 NewEncoder（EncoderConfig）一致，差异点：
//   - 采样率按输入支持（8000/12000/16000/24000/48000），16k 为本轨主用规格；
//   - 应用语义固定 OPUS_APPLICATION_VOIP（CELT 版 go-opus 固定 AUDIO），
//     任务决策（W14 前置）：16k TTS 语音输出按语音优化信号处理；
//   - 不设 FORCE_MODE，模式由 libopus 自动决策（16k 下 SILK/WB，W12 结论）。
//
// 码控行为：VBR on + Constrained VBR（显式设 1，对齐 libopus 默认与本包 CELT
// 版 ConstrainedVBR=true 的固化行为）；bitrate 0 表示 OPUS_AUTO，正值钳位到
// [500, 750000*Channels]（对齐 CELT 版语义）；complexity 0 表示库默认 10。
//
// 系统 libopus 不可用（未安装/dlopen 失败/符号缺失）时返回显式错误（含部署
// 提示），不做静默降级——16k 编码宁可不服务也不能掉 CELT。
func NewPuregoEncoder(cfg EncoderConfig) (*PuregoEncoder, error) {
	switch cfg.SampleRate {
	case 8000, 12000, 16000, 24000, 48000:
	default:
		return nil, fmt.Errorf("opuscodec: purego 轨非法采样率 %d（取 8000/12000/16000/24000/48000）", cfg.SampleRate)
	}
	switch cfg.FrameDurationMs {
	case 5, 10, 20, 40, 60:
	default:
		return nil, fmt.Errorf("opuscodec: purego 轨非法帧长 %v ms（取 5/10/20/40/60）", cfg.FrameDurationMs)
	}
	if cfg.Channels < 1 || cfg.Channels > 2 {
		return nil, fmt.Errorf("opuscodec: purego 轨非法声道数 %d（取 1 或 2）", cfg.Channels)
	}
	if cfg.Bitrate < 0 {
		return nil, fmt.Errorf("opuscodec: purego 轨非法码率 %d（取正数 bits/s 或 0 表示自动）", cfg.Bitrate)
	}
	if cfg.Complexity < 0 || cfg.Complexity > puregoMaxComplexity {
		return nil, fmt.Errorf("opuscodec: purego 轨非法复杂度 %d（取 1..%d，0 表示默认）", cfg.Complexity, puregoMaxComplexity)
	}
	if err := loadOpusLib(); err != nil {
		return nil, err
	}

	bitrate := int32(opusAutoBitrate)
	if cfg.Bitrate > 0 {
		// 钳位对齐 CELT 版：先在 Go 侧收窄，防 64 位值溢出 int32 后误成 OPUS_AUTO。
		if maxBitrate := 750000 * cfg.Channels; cfg.Bitrate > maxBitrate {
			bitrate = int32(maxBitrate)
		} else {
			bitrate = int32(cfg.Bitrate)
		}
		if bitrate < 500 {
			bitrate = 500
		}
	}
	complexity := int32(cfg.Complexity)
	if complexity == 0 {
		complexity = puregoMaxComplexity
	}

	var cerr int32
	st := opusEncoderCreate(int32(cfg.SampleRate), int32(cfg.Channels), opusAppVoIP, &cerr)
	if st == 0 || cerr != 0 {
		return nil, fmt.Errorf("opuscodec: purego 轨创建编码器失败(sampleRate=%d channels=%d): %s",
			cfg.SampleRate, cfg.Channels, opusErrorText(cerr))
	}
	enc := &PuregoEncoder{
		st:      st,
		cfg:     cfg,
		samples: cfg.SampleRate * cfg.FrameDurationMs / 1000,
	}
	// GC 兜底：调用方漏 Close 时随对象回收释放 C 侧编码器内存。
	runtime.SetFinalizer(enc, (*PuregoEncoder).Close)
	// ctl 顺序：先 VBR/约束（libopus 默认值显式固化，与 hraban 等不设置 VBR 的
	// 封装终态一致，保证双实现对照可字节级对齐），再 bitrate/complexity。
	ctlSeq := []struct {
		request int32
		value   int32
	}{
		{opusSetVBRRequest, 1},
		{opusSetVBRConstrRequest, 1},
		{opusSetBitrateRequest, bitrate},
		{opusSetComplexityRequest, complexity},
	}
	for _, ctl := range ctlSeq {
		if rc := opusEncoderCtlSet(enc.st, ctl.request, ctl.value); rc < 0 {
			enc.Close()
			return nil, fmt.Errorf("opuscodec: purego 轨设置 ctl(%d=%d) 失败: %s", ctl.request, ctl.value, opusErrorText(rc))
		}
	}
	var lookahead int32
	if rc := opusEncoderCtlGet(enc.st, opusGetLookaheadRequest, &lookahead); rc < 0 {
		enc.Close()
		return nil, fmt.Errorf("opuscodec: purego 轨读取 lookahead 失败: %s", opusErrorText(rc))
	}
	// pre-skip 归一到 48kHz（对齐 go-opus PreSkip 语义：OPUS_GET_LOOKAHEAD 返回
	// 编码采样率下样本数，容器 OpusHead 必须写 48kHz 归一值）。
	enc.preSkip = int(lookahead) * 48000 / cfg.SampleRate
	return enc, nil
}

// SamplesPerFrame 返回每帧每声道样本数（如 16k/20ms = 320），调用方按
// 该值 * Channels 准备交织 PCM。
func (e *PuregoEncoder) SamplesPerFrame() int { return e.samples }

// PreSkip 返回编码器 pre-skip，恒为 48kHz 归一值（语义对齐 CELT 版）。
func (e *PuregoEncoder) PreSkip() int { return e.preSkip }

// Encode 编码一帧交织 int16 PCM 到 out，返回 packet 字节数（out[:n] 即 packet）。
//
// 参数与错误语义对齐 CELT 版 Encode：pcm 长度必须等于 SamplesPerFrame()*Channels，
// 帧长不符返回错误（保证喂帧节奏与配置一致，防止错帧破坏编码连续状态）；out 为
// 调用方提供的输出缓冲，为空返回错误。libopus 在 out 容量不足时会降码率适配而
// 不是报错（opus_encoder.c），容量给足 1276 字节/20ms 单帧可完全容纳 VBR packet。
func (e *PuregoEncoder) Encode(pcm []int16, out []byte) (int, error) {
	if e == nil || e.st == 0 {
		return 0, fmt.Errorf("opuscodec: purego 编码器已关闭或未初始化")
	}
	if want := e.samples * e.cfg.Channels; len(pcm) != want {
		return 0, fmt.Errorf("opuscodec: 帧长不符 got=%d want=%d（%v ms × %d 声道 @%d Hz）",
			len(pcm), want, e.cfg.FrameDurationMs, e.cfg.Channels, e.cfg.SampleRate)
	}
	if len(out) == 0 {
		return 0, fmt.Errorf("opuscodec: 输出缓冲为空")
	}
	// pcm/out 为 Go 内存，opus_encode 同步消费不保留指针，符合 cgo 指针规则。
	n := opusEncode(e.st, &pcm[0], int32(e.samples), &out[0], int32(len(out)))
	if n < 0 {
		return 0, fmt.Errorf("opuscodec: purego 编码失败: %s", opusErrorText(n))
	}
	return int(n), nil
}

// Reset 清空编码器内部状态（OPUS_RESET_STATE），用于流切换/重连场景；配置保持
// 不变。语义对齐 CELT 版 Reset。
func (e *PuregoEncoder) Reset() {
	if e == nil || e.st == 0 {
		return
	}
	_ = opusEncoderGetReset(e.st, opusResetStateRequest)
}

// Close 释放 C 侧编码器内存；重复调用安全。Close 后 Encode/Reset 返回错误或
// 空操作。
func (e *PuregoEncoder) Close() {
	if e == nil || e.st == 0 {
		return
	}
	runtime.SetFinalizer(e, nil)
	opusEncoderDestroy(e.st)
	e.st = 0
}
