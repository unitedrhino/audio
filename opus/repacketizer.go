// repacketizer.go 实现纯 Go 的 Opus Repacketizer（RFC 6716 码流级包合并）。
// 职责：把同一 Opus 流配置（TOC 高 6 位一致）的多个裸 packet 无损重组为单个
// packet，替代 aisvr 原 cgo libopus repacketizer（TASK-151 W9）。合并在「帧」
// 粒度进行：先按 TOC 分帧规则把每个输入 packet 拆成子帧，再按累计帧数重新选码
// 封装，禁止跨帧字节拼接；字节级行为对齐 libopus v1.5.2 src/repacketizer.c，
// 对照测试见 aisvr audio 包 repacketizer_cgo_compare_test.go。
//
// # TOC 字节布局（RFC 6716 §3.1）
//
//	bit 7..3  config：编码模式/音频带宽/帧长（SILK 0-11 / Hybrid 12-15 / CELT 16-31）
//	bit 2     s：stereo 标志
//	bit 1..0  c：帧数编码 code（0 单帧 / 1 两等长帧 / 2 两帧带首帧长度 / 3 帧计数+码表）
//
// 合并包的高 6 位（config+s）沿用首个 packet，code 按总帧数重选：1 帧 code 0
// （帧数据直通）、2 帧等长 code 1、2 帧不等长 code 2、3-48 帧 code 3。
//
// # code 3 帧计数与码表（RFC 6716 §3.2.5/§3.3.4）
//
// 第二字节低 6 位为帧数（1-48），bit 6 为 padding 标志（本实现输出不带
// padding，解析输入时支持并丢弃），bit 7 为 VBR 标志：CBR（全部帧等长）不带
// 码表；VBR 对除最后一帧外的每帧写一个长度字段（最后一帧由包尾隐含，故不得
// 超过长度字段可表达的最大值 1275 字节）。长度字段编码：值 <252 占 1 字节；
// ≥252 占 2 字节，size = 4*data[1] + data[0]。
//
// # 120ms 上限依据
//
// RFC 6716 规定单 packet ≤120ms。libopus 在 cat 阶段按「累计帧数 × 单帧样本数
// （8kHz 尺度）≤ 960」强制（repacketizer.c cat_impl）；因最短帧为 2.5ms，该式
// 同时蕴含 48 帧上限，与分帧解析内 5760@48kHz 的约束一致。多帧累计超限（如
// 20ms 帧第 7 个）在 Cat 阶段报错。
package opus

import (
	"errors"
	"fmt"
)

// MaxPacketDurationMs 为 Opus 单 packet 时长上限（RFC 6716：120ms），与 cgo
// 侧旧实现的强制上限一致。
const MaxPacketDurationMs = 120

// 错误分类：调用方以 errors.Is 判定具体原因；所有错误均为不可恢复的输入问题，
// 失败的 Cat 不改变 Repacketizer 已追加状态。
var (
	// ErrInvalidPacket 表示输入不是合法的裸 Opus packet（空、截断或分帧字段非法）。
	ErrInvalidPacket = errors.New("opuscodec: 非法 Opus packet")
	// ErrConfigMismatch 表示追加 packet 的 TOC config/声道与首个 packet 不一致。
	ErrConfigMismatch = errors.New("opuscodec: TOC 配置/声道与前序 packet 不一致")
	// ErrTooLong 表示累计时长超过 RFC 6716 的 120ms 单包上限。
	ErrTooLong = errors.New("opuscodec: 合并总时长超过 120ms 上限")
	// ErrNoFrames 表示未追加任何 packet 就调用 Out。
	ErrNoFrames = errors.New("opuscodec: 未追加任何 packet")
	// ErrBufferTooSmall 表示 Out 的输出缓冲容纳不下合并结果。
	ErrBufferTooSmall = errors.New("opuscodec: 输出缓冲不足")
)

// Repacketizer 将多个属于同一 Opus 流配置（TOC config+stereo 位一致）的裸
// packet 无损重组为一个 packet。语义对齐 libopus opus_repacketizer：cat 按
// TOC 分帧规则登记各子帧，Out 时按总帧数重选 code（0/1/2/3）重新封装。非并发安全。
type Repacketizer interface {
	// Cat 追加一个裸 Opus packet（帧粒度登记）。packet 为空、分帧解析失败、
	// TOC 配置/声道与前序不一致或累计时长超过 120ms 时返回错误，此时实例
	// 状态不变。
	Cat(pkt []byte) error

	// Out 输出当前已追加帧重组后的单 packet，写入 out 前 count 字节并返回
	// count；out 容量不足返回 ErrBufferTooSmall（out 不被部分改写）。未追加
	// 任何 packet 时返回 ErrNoFrames。输出后状态保留，可继续 Cat 或 Reset。
	Out(out []byte) (int, error)

	// Reset 清空已追加的 packet，复用实例开始新一轮重组（可换新配置）。
	Reset()
}

// repacketizerMaxFrames 为 Opus packet 帧数上限：code 3 计数 6 bit 且最短帧
// 2.5ms（120ms/2.5ms = 48），两者取交集即 48。
const repacketizerMaxFrames = 48

// repacketizerMaxFrameBytes 为隐含长度帧的字节上限：显式长度字段最大表达
// 1275 字节，由包尾隐含的最后一帧同样不得超过（libopus opus_packet_parse_impl）。
const repacketizerMaxFrameBytes = 1275

// repacketizer 是 Repacketizer 的纯 Go 实现。帧数据零拷贝引用调用方 buffer，
// Cat 后调用方不得复用其入参底层数组直至 Reset。
type repacketizer struct {
	toc       byte
	nbFrames  int
	frames    [repacketizerMaxFrames][]byte
	frameSize int // 单帧在 8kHz 尺度的样本数（20ms→160），120ms 上限判据为 ≤960
}

// NewRepacketizer 创建 Repacketizer 实例。
func NewRepacketizer() (Repacketizer, error) {
	return &repacketizer{}, nil
}

// Cat 见 Repacketizer 接口。校验顺序对齐 libopus opus_repacketizer_cat_impl：
// 空 packet → config 一致性 → 分帧解析 → 120ms 累计上限；全部通过后才落位帧
// 引用，失败不污染已追加状态。
func (r *repacketizer) Cat(pkt []byte) error {
	if len(pkt) < 1 {
		return fmt.Errorf("%w: packet 为空", ErrInvalidPacket)
	}
	if r.nbFrames == 0 {
		// 首包锁定 config+stereo；此时即使解析失败也可整体重来（空状态下
		// toc 不参与一致性检查，与 libopus 空状态行为一致）
		r.toc = pkt[0]
		r.frameSize = opusSamplesPerFrame(pkt[0], 8000)
	} else if r.toc&0xFC != pkt[0]&0xFC {
		// 仅要求高 6 位一致：code 位描述各包自己的分帧方式，允许不同
		return fmt.Errorf("%w: 0x%02x vs 0x%02x", ErrConfigMismatch, pkt[0], r.toc)
	}
	// 先解析到局部 sizes 并全部校验，再统一落位，失败不留下半套帧
	var sizes [repacketizerMaxFrames]int
	count, first, err := parseOpusFrames(pkt, &sizes)
	if err != nil {
		return fmt.Errorf("%w: 分帧解析失败: %v", ErrInvalidPacket, err)
	}
	// 120ms 上限：累计帧数 × 单帧 8kHz 样本数 ≤ 960（libopus cat_impl 同式，
	// frameSize/8 即单帧毫秒数）
	if (r.nbFrames+count)*r.frameSize > 960 {
		return fmt.Errorf("%w: 追加后累计 %d 帧 × %dms 超出 %dms",
			ErrTooLong, r.nbFrames+count, r.frameSize/8, MaxPacketDurationMs)
	}
	for i := 0; i < count; i++ {
		r.frames[r.nbFrames] = pkt[first : first+sizes[i] : first+sizes[i]]
		r.nbFrames++
		first += sizes[i]
	}
	return nil
}

// Out 见 Repacketizer 接口。封装选码与字节排布逐行对齐 libopus
// opus_repacketizer_out_range（无 padding/extension 路径）。
func (r *repacketizer) Out(out []byte) (int, error) {
	if r.nbFrames == 0 {
		return 0, ErrNoFrames
	}
	frames := r.frames[:r.nbFrames]
	count := len(frames)
	toc := r.toc & 0xFC // 保留 config+stereo，code 位按输出帧数重编
	switch {
	case count == 1:
		// code 0：单帧直通
		tot := 1 + len(frames[0])
		if tot > len(out) {
			return 0, fmt.Errorf("%w: code 0 需要 %d 字节", ErrBufferTooSmall, tot)
		}
		out[0] = toc
		copy(out[1:], frames[0])
		return tot, nil
	case count == 2 && len(frames[0]) == len(frames[1]):
		// code 1：两等长帧，无需长度字段
		tot := 1 + 2*len(frames[0])
		if tot > len(out) {
			return 0, fmt.Errorf("%w: code 1 需要 %d 字节", ErrBufferTooSmall, tot)
		}
		out[0] = toc | 0x1
		copy(out[1:], frames[0])
		copy(out[1+len(frames[0]):], frames[1])
		return tot, nil
	case count == 2:
		// code 2：首帧长度显式编码，次帧由包尾隐含；总长 = TOC + 长度字段 + 两帧
		tot := 1 + len(frames[0]) + len(frames[1]) + opusSizeFieldLen(len(frames[0]))
		if tot > len(out) {
			return 0, fmt.Errorf("%w: code 2 需要 %d 字节", ErrBufferTooSmall, tot)
		}
		out[0] = toc | 0x2
		n := encodeOpusSize(len(frames[0]), out[1:])
		copy(out[1+n:], frames[0])
		copy(out[1+n+len(frames[0]):], frames[1])
		return tot, nil
	default:
		// code 3：帧计数字节 +（VBR 时）码表；全部帧等长按 CBR 省略码表
		vbr := false
		for _, f := range frames[1:] {
			if len(f) != len(frames[0]) {
				vbr = true
				break
			}
		}
		tot := 2
		if vbr {
			for _, f := range frames[:count-1] {
				tot += opusSizeFieldLen(len(f)) + len(f)
			}
			tot += len(frames[count-1])
		} else {
			tot += count * len(frames[0])
		}
		if tot > len(out) {
			return 0, fmt.Errorf("%w: code 3 需要 %d 字节", ErrBufferTooSmall, tot)
		}
		out[0] = toc | 0x3
		if vbr {
			out[1] = byte(count) | 0x80
		} else {
			out[1] = byte(count)
		}
		p := 2
		if vbr { // 码表位于帧计数字节之后、帧数据之前
			for _, f := range frames[:count-1] {
				p += encodeOpusSize(len(f), out[p:])
			}
		}
		for _, f := range frames {
			copy(out[p:], f)
			p += len(f)
		}
		return tot, nil
	}
}

// Reset 见 Repacketizer 接口。同步清掉帧引用，避免继续钉住已释放语义的旧
// packet buffer。
func (r *repacketizer) Reset() {
	clear(r.frames[:r.nbFrames])
	r.nbFrames = 0
}

// parseOpusFrames 按 RFC 6716 §3.2-§3.4 分帧规则解析裸 packet（对齐 libopus
// opus_packet_parse_impl 的非自界定模式），把各帧长度写入 sizes 并返回帧数与
// 首帧偏移。任何截断或非法字段返回错误；帧长可为 0（DTX）。帧内 padding 有
// 效但被丢弃（libopus repacketizer 的 extension 重建路径不在此实现，服务端
// 码流不含 padding/extension）。
func parseOpusFrames(pkt []byte, sizes *[repacketizerMaxFrames]int) (count, first int, err error) {
	remaining := len(pkt) - 1 // TOC 之后的可用字节数
	first = 1                 // 帧数据一律从 TOC 之后开始（code 2/3 分支再随头部字段后移）
	lastSize := remaining     // 由包尾隐含的最后一帧长度
	switch pkt[0] & 0x3 {
	case 0: // 单帧
		count = 1
	case 1: // 两等长帧：payload 必须能平分
		count = 2
		if remaining&0x1 != 0 {
			return 0, 0, errors.New("code 1 packet payload 为奇数字节，无法等分")
		}
		lastSize = remaining / 2
		sizes[0] = lastSize
	case 2: // 两帧，首帧长度显式编码
		count = 2
		nb, size := parseOpusSize(pkt[1:], remaining)
		if nb < 0 {
			return 0, 0, errors.New("code 2 packet 长度字段截断")
		}
		remaining -= nb
		if size > remaining {
			return 0, 0, errors.New("code 2 packet 首帧长度超出包长")
		}
		sizes[0] = size
		first = 1 + nb
		lastSize = remaining - size
	default: // code 3：帧计数 + 可选 padding + 可选码表
		if remaining < 1 {
			return 0, 0, errors.New("code 3 packet 缺少帧计数字节")
		}
		ch := pkt[1]
		count = int(ch & 0x3F)
		// 帧数约束（libopus 同式）：>0 且 帧数 × 单帧 48kHz 样本数 ≤ 5760
		//（即 ≤120ms，同时把 count 压到 ≤48，保证 sizes 数组不越界）
		if count <= 0 || opusSamplesPerFrame(pkt[0], 48000)*count > 5760 {
			return 0, 0, fmt.Errorf("code 3 packet 帧数 %d 非法", count)
		}
		pos := 2
		remaining--
		if ch&0x40 != 0 { // padding 描述符：255 表示 254 字节并续读，其余值收尾
			for {
				if remaining <= 0 {
					return 0, 0, errors.New("code 3 packet padding 描述符截断")
				}
				p := int(pkt[pos])
				pos++
				remaining--
				tmp := p
				if p == 255 {
					tmp = 254
				}
				remaining -= tmp
				if remaining < 0 {
					return 0, 0, errors.New("code 3 packet padding 超出包长")
				}
				if p != 255 {
					break
				}
			}
		}
		if ch&0x80 != 0 { // VBR：码表显式给出除末帧外各帧长度
			lastSize = remaining
			for i := 0; i < count-1; i++ {
				nb, size := parseOpusSize(pkt[pos:], remaining)
				if nb < 0 {
					return 0, 0, errors.New("code 3 packet 码表截断")
				}
				remaining -= nb
				if size > remaining {
					return 0, 0, errors.New("code 3 packet 帧长度超出剩余字节")
				}
				sizes[i] = size
				pos += nb
				lastSize -= nb + size
			}
			if lastSize < 0 {
				return 0, 0, errors.New("code 3 packet 码表合计超出包长")
			}
		} else { // CBR：剩余字节必须能按帧数整除等分
			lastSize = remaining / count
			if lastSize*count != remaining {
				return 0, 0, errors.New("code 3 CBR packet 剩余字节无法按帧数等分")
			}
			for i := 0; i < count-1; i++ {
				sizes[i] = lastSize
			}
		}
		first = pos
	}
	if lastSize > repacketizerMaxFrameBytes {
		return 0, 0, fmt.Errorf("隐含末帧长度 %d 超过 1275 上限", lastSize)
	}
	sizes[count-1] = lastSize
	return count, first, nil
}

// parseOpusSize 解码一个帧长度字段（对齐 libopus parse_size）：值 <252 占
// 1 字节；≥252 占 2 字节（size = 4*data[1] + data[0]）。length 为逻辑可用
// 字节数（不含 padding），截断时返回 (-1, -1)。
func parseOpusSize(data []byte, length int) (nbytes, size int) {
	if length < 1 {
		return -1, -1
	}
	if data[0] < 252 {
		return 1, int(data[0])
	}
	if length < 2 {
		return -1, -1
	}
	return 2, 4*int(data[1]) + int(data[0])
}

// encodeOpusSize 写一个帧长度字段（对齐 libopus encode_size，parseOpusSize 的
// 逆变换），返回写入字节数；调用方保证 out 至少有 opusSizeFieldLen(size) 容量。
func encodeOpusSize(size int, out []byte) int {
	if size < 252 {
		out[0] = byte(size)
		return 1
	}
	out[0] = byte(252 + size&0x3)
	out[1] = byte((size - int(out[0])) >> 2)
	return 2
}

// opusSizeFieldLen 返回帧长度字段的编码字节数。
func opusSizeFieldLen(size int) int {
	if size < 252 {
		return 1
	}
	return 2
}

// opusSamplesPerFrame 返回 TOC 对应单帧在采样率 fs 下的每声道样本数（对齐
// libopus opus_packet_get_samples_per_frame）：SILK 10/20/40/60ms、Hybrid
// 10/20ms、CELT 2.5/5/10/20ms。
func opusSamplesPerFrame(toc byte, fs int) int {
	switch {
	case toc&0x80 != 0: // CELT-only（config 16-31）
		return (fs << (int(toc>>3) & 0x3)) / 400
	case toc&0x60 == 0x60: // Hybrid（config 12-15）
		if toc&0x08 != 0 {
			return fs / 50 // 20ms
		}
		return fs / 100 // 10ms
	default: // SILK（config 0-11）
		shift := int(toc>>3) & 0x3
		if shift == 3 {
			return fs * 60 / 1000
		}
		return (fs << shift) / 100
	}
}
