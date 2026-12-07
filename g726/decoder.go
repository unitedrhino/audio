// Package g726 提供 ITU-T G.726 32 kbit/s ADPCM 的纯 Go 流式解码，归入
// audio 统一音频编解码目录（TASK-166 摄像头音频兼容转码后续），供
// avsvr 等服务在 RTP 解包后按帧调用，不感知 RTSP/RTP/SDP 协议。
//
// 本包只支持 32 kbit/s（每样本 4-bit 码字）档位：输入为裸 ADPCM 负载，
// 输出为 little-endian int16（s16le）8 kHz 单声道 PCM。负载打包方向必须
// 由调用方显式选择：
//
//   - PackingRTP：RFC 3551 §4.5.4 的 G726-32 方向，首个码字的最低有效位
//     对齐八位组最低有效位（little-endian / right-justified，FFmpeg 的
//     g726le 方向）。每个负载字节含两个完整码字，任意整字节长度均有效。
//   - PackingAAL2：ITU-T I.366.2 Annex E 方向，与 RTP 相反，最早码字置于
//     八位组最高有效位（big-endian / left-justified，FFmpeg 的 g726 方向）。
//     32 kbit/s 的 1 ms EDU 为 4 字节；本解码器只解析连续码字，EDU 分帧
//     与长度检查由上游负责。
//
// G.726 为有状态 ADPCM：自适应预测器、量化步长与音调检测跨包连续，同一
// 媒体流必须按序送入同一 Decoder 实例；实例非并发安全。新流、断流恢复或
// 重置时调用 Reset。
//
// # 算法来源与标准一致性
//
// 算术按 ITU-T G.726 (12/90) 第 4 章子块规范独立编写，并按官方 G.191
// STL 位级参考的 word 宽度（16-bit 回绕、13/14/17-bit 中间量）逐子块对齐；
// 实现已通过官方 G.191 G.726 模块 32 kbit/s 序列（i32 → SR<<2 线性重建）
// 的全量逐字节对照（32,768 字节），该受限序列仅本地临时使用、不随仓库
// 再分发。详情与来源链接见 testdata/README.txt。
package g726

import (
	"errors"
	"fmt"
	"io"
)

// w16 模拟官方参考的 16-bit word 回绕；s16 把 16-bit 无符号域转为二补码。
func w16(v int) int { return v & 0xFFFF }

// s16 把 16-bit 无符号值转换回有符号域。
func s16(v int) int {
	v = w16(v)
	if v >= 0x8000 {
		return v - 0x10000
	}
	return v
}

var (
	// ErrClosed 表示解码器已关闭；正常关闭后可通过 Reset 开始新流。
	ErrClosed = errors.New("g726: 解码器已关闭")
	// ErrPayloadTooLarge 表示输入长度无法安全换算为输出 PCM 字节数。
	ErrPayloadTooLarge = errors.New("g726: 输入负载过大")
)

// 32 kbit/s 常数表：dqlntab 为码字 → 归一化对数增量（G.726 表 3/G.726，
// 官方以 2048 表示 -2048 的 12-bit 域），witab/fiTab 为负码字镜像排列。
var dqlntab32 = [16]int{2048, 4, 135, 213, 273, 323, 373, 425, 425, 373, 323, 273, 213, 135, 4, 2048}
var witab32 = [16]int{4084, 18, 41, 64, 112, 198, 355, 1122, 1122, 355, 198, 112, 64, 41, 18, 4084}
var fitab32 = [16]int{0, 0, 0, 1, 1, 1, 3, 7, 7, 3, 1, 1, 1, 0, 0, 0}

// state 保存解码器全部内部状态，字段宽度与官方 G726_state 一致
// （yl 为 19-bit 定标 long，其余按标准表 6/G.726 位宽回绕）。
type state struct {
	yl                           int // 锁定（稳态）量化步长乘子
	yu                           int // 非稳态量化步长乘子
	dms                          int // F(I) 序列短期平均
	dml                          int // F(I) 序列长期平均
	ap                           int // 速度控制参数
	a1, a2                       int // 二阶预测器系数
	b                            [6]int
	pk0, pk1                     int // dq+sez 符号的延迟副本
	dq0                          int // 量化差信号延迟 0（signed magnitude 浮点字）
	dq1, dq2, dq3, dq4, dq5, dq6 int // 延迟 1..6
	tdr                          int // 延迟音调检测标志
	sr0, sr1                     int // 重建信号延迟 0/1（signed magnitude 浮点字）
}

// newState 返回官方 reset 值：yl=34816、yu=544，dq/sr 历史为 32。
func newState() *state {
	return &state{yl: 34816, yu: 544,
		dq0: 32, dq1: 32, dq2: 32, dq3: 32, dq4: 32, dq5: 32, dq6: 32,
		sr0: 32, sr1: 32}
}

// fexp 按官方 if 链返回 1+floor(log2(mag))（mag=0 → 0，mag=1 → 1，
// mag=2..3 → 2，mag=4..7 → 3，依此类推），供 11-bit 浮点定标使用。
func fexp(mag int) int {
	for e := 14; e >= 0; e-- {
		if mag >= 1<<uint(e) {
			return e + 1
		}
	}
	return 0
}

// floata 把 signed-magnitude dq 转为 1s+4e+6m 浮点字（标准 FLOAT A）。
func floata(dq int) int {
	dqs := (dq >> 15) & 1
	mag := dq & 32767
	e := fexp(mag)
	mant := 32
	if mag != 0 {
		mant = (mag << 6) >> e
	}
	return w16((dqs << 10) + (e << 6) + mant)
}

// floatb 把二补码 sr 转为 1s+4e+6m 浮点字（标准 FLOAT B）。
func floatb(sr int) int {
	srr := w16(sr)
	srs := srr >> 15
	mag := srr
	if srs != 0 {
		mag = (65536 - srr) & 32767
	}
	e := fexp(mag)
	mant := 32
	if mag != 0 {
		mant = (mag << 6) >> e
	}
	return w16((srs << 10) + (e << 6) + mant)
}

// fmult 计算 14-bit 系数与浮点状态的整数乘积（标准 FMULT）；先按官方把
// 系数右移两位再转 signed magnitude，与 Sun 简化式结果一致。
func fmult(an, srn int) int {
	an1 := w16(an)
	srn1 := w16(srn)
	ans := an1 >> 15
	anmag := an1 >> 2
	if ans != 0 {
		anmag = (16384 - (an1 >> 2)) & 8191
	}
	anexp := fexp(anmag)
	anmant := 32
	if anmag != 0 {
		anmant = (anmag << 6) >> anexp
	}
	srns := srn1 >> 10
	srnexp := (srn1 >> 6) & 15
	srnmant := srn1 & 63
	wans := srns ^ ans
	wanexp := srnexp + anexp
	wanmant := ((srnmant * anmant) + 48) >> 4
	var wanmag int
	if wanexp <= 26 {
		wanmag = (wanmant << 7) >> (26 - wanexp)
	} else {
		wanmag = ((wanmant << 7) << (wanexp - 26)) & 32767
	}
	wan := wanmag
	if wans != 0 {
		wan = (65536 - wanmag) & 0xFFFF
	}
	return s16(wan)
}

// accum 按官方 16-bit 模累加预测器部分积，输出信号估计 se 与部分估计 sez。
func (st *state) accum(wa1, wa2 int, wb [6]int) (se, sez int) {
	sezi := 0
	for i := 0; i < 6; i++ {
		sezi = w16(sezi + wb[i])
	}
	sei := w16(sezi + wa2)
	sei = w16(sei + wa1)
	sez = s16(sezi >> 1)
	se = s16(sei >> 1)
	return
}

// addb 把量化差信号加到信号估计形成重建信号（标准 ADDB，16-bit 二补码域）。
func addb(dq, se int) int {
	dq1 := w16(dq)
	dqs := (dq1 >> 15) & 1
	dqi := dq1
	if dqs != 0 {
		dqi = (65536 - (dq1 & 32767)) & 0xFFFF
	}
	se1 := w16(se)
	ses := se1 >> 14
	sei := se1
	if ses != 0 {
		sei = (1 << 15) + se1
	}
	return s16(dqi + sei)
}

// addc 求 dq+sez 的符号（标准 ADDC）。官方以 sez>>14 两位判定并把 32768
// 加回补偿右移损失的半位；pk0=符号位，sigpk 指示和为零。
func addc(dq, sez int) (pk0, sigpk int) {
	dq1 := w16(dq)
	sez1 := w16(sez)
	dqs := (dq1 >> 15) & 1
	dqi := dq1
	if dqs != 0 {
		dqi = (65536 - (dq1 & 32767)) & 0xFFFF
	}
	sezs := sez1 >> 14
	sezi := sez1
	if sezs != 0 {
		sezi = sez1 + (1 << 15)
	}
	dqsez := w16(dqi + sezi)
	pk0 = 0
	if dqsez >= 0x8000 {
		pk0 = 1
	}
	sigpk = 0
	if dqsez == 0 {
		sigpk = 1
	}
	return
}

// reconst32 返回 4-bit 码字的归一化对数增量与符号（标准 RECONST）。
func reconst32(i int) (dqln, dqs int) {
	return dqlntab32[i&0xF], (i >> 3) & 1
}

// antilog 把对数域增量反量化为差信号（标准 ADDA+ANTILOG，12-bit 域，
// bit11 为负域标志）。
func antilog(dql, dqs int) int {
	dql = dql & 0xFFF
	ds := (dql >> 11) & 1
	dex := (dql >> 7) & 15
	dmn := dql & 127
	dqt := dmn + 128
	dqmag := 0
	if ds == 0 && dex <= 14 {
		dqmag = (dqt << 7) >> (14 - dex)
	}
	return s16((dqs << 15) + dqmag)
}

// limb 官方限幅：yut 超出 [544,5120] 折返边界（标准 LIMB 的 13-bit 判定）。
func limb(yut int) int {
	geul := ((yut + 11264) & 16383) >> 13
	gell := ((yut + 15840) & 16383) >> 13
	if gell == 1 {
		return 544
	}
	if geul == 0 {
		return 5120
	}
	return yut
}

// filtd 更新快速量化步长乘子（标准 FILTD，17-bit 中间域）。
func (st *state) filtd(wi, y int) int {
	dif := ((wi << 5) + 131072 - y) & 0x1FFFF
	difs := dif >> 16
	difsx := dif >> 5
	if difs != 0 {
		difsx += 4096
	}
	return (y + difsx) & 8191
}

// filte 更新慢速量化步长乘子（标准 FILTE，19-bit 定标）。
func (st *state) filte() int {
	dif := (st.yu + ((1048576 - st.yl) >> 6)) & 16383
	difs := dif >> 13
	difsx := dif
	if difs != 0 {
		difsx += 507904
	}
	return (st.yl + difsx) & 524287
}

// lima 限制速度控制参数（标准 LIMA）。
func (st *state) lima() int {
	if st.ap >= 256 {
		return 64
	}
	return st.ap >> 2
}

// mix 按速度控制参数混合快/慢步长（标准 MIX，14-bit 域）。
func (st *state) mix(yu, yl, al int) int {
	dif := (yu + 16384 - (yl >> 6)) & 16383
	difs := dif >> 13
	difm := dif
	if difs != 0 {
		difm = (16384 - dif) & 8191
	}
	prodm := (difm * al) >> 6
	prod := prodm
	if difs != 0 {
		prod = (16384 - prodm) & 16383
	}
	return ((yl >> 6) + prod) & 8191
}

// filta 更新 F(I) 短期平均（标准 FILTA）。
func (st *state) filta(fi int) int {
	dif := ((fi << 9) + 8192 - st.dms) & 8191
	difs := dif >> 12
	difsx := dif >> 5
	if difs != 0 {
		difsx += 3840
	}
	return (difsx + st.dms) & 4095
}

// filtb 更新 F(I) 长期平均（标准 FILTB）。
func (st *state) filtb(fi int) int {
	dif := ((fi << 11) + 32768 - st.dml) & 32767
	difs := dif >> 14
	difsx := dif >> 7
	if difs != 0 {
		difsx += 16128
	}
	return (difsx + st.dml) & 16383
}

// filtc 低通速度控制参数（标准 FILTC）。
func (st *state) filtc(ax int) int {
	dif := ((ax << 9) + 2048 - st.ap) & 2047
	difs := dif >> 10
	difsx := dif >> 4
	if difs != 0 {
		difsx += 896
	}
	return (difsx + st.ap) & 1023
}

// subtc 速度控制量化（标准 SUBTC）；官方以当前 mix 步长参与判定。
func (st *state) subtc(tdp int) int {
	dif := ((st.dms << 2) + 32768 - st.dml) & 32767
	difs := dif >> 14
	difm := dif
	if difs != 0 {
		difm = (32768 - dif) & 16383
	}
	dthr := st.dml >> 3
	y := st.mix(st.yu, st.yl, st.lima())
	if y >= 1536 && difm < dthr && tdp == 0 {
		return 0
	}
	return 1
}

// upa1 更新一阶预测系数（标准 UPA1，增益 ±3/256、泄漏 1/256）。
func upa1(pk0, pk1, a1, sigpk int) int {
	a11 := w16(a1)
	pks := pk0 ^ pk1
	uga1 := 192
	if pks != 0 {
		uga1 = 65344
	}
	if sigpk == 1 {
		uga1 = 0
	}
	a1s := a11 >> 15
	ash := a11 >> 8
	ula1 := 65536 - ash
	if a1s != 0 {
		ula1 = 65536 - (ash + 65280)
	}
	ula1 = w16(ula1)
	ua1 := w16(uga1 + ula1)
	return s16(a11 + ua1)
}

// upa2 更新二阶预测系数（标准 UPA2，含 f(a1) 限幅与 18-bit 域）。
func upa2(pk0, pk1, pk2, a2, a1, sigpk int) int {
	a11 := w16(a1)
	a21 := w16(a2)
	pks1 := pk0 ^ pk1
	pks2 := pk0 ^ pk2
	uga2a := 16384
	if pks2 != 0 {
		uga2a = 114688
	}
	a1s := a11 >> 15
	var fa1 int
	if a1s == 0 {
		fa1 = a11 << 2
		if a11 > 8191 {
			fa1 = 8191 << 2
		}
	} else {
		fa1 = (a11 << 2) & 131071
		if a11 < 57345 {
			fa1 = 24577 << 2
		}
	}
	fa := fa1
	if pks1 == 0 {
		fa = (131072 - fa1) & 131071
	}
	uga2b := (uga2a + fa) & 131071
	uga2s := uga2b >> 16
	uga2 := 0
	if sigpk != 1 {
		if uga2s != 0 {
			uga2 = (uga2b >> 7) + 64512
		} else {
			uga2 = uga2b >> 7
		}
	}
	a2s := a21 >> 15
	ula2 := w16(65536 - (a21 >> 7))
	if a2s != 0 {
		ula2 = w16(65536 - ((a21 >> 7) + 65024))
	}
	ua2 := w16(uga2 + ula2)
	return s16(a21 + ua2)
}

// limc 限制二阶系数到 ±0.75（标准 LIMC，16-bit 无符号比较域）。
func limc(a2t int) int {
	a2t1 := w16(a2t)
	a2ul := 12288
	a2ll := 53248
	if a2t1 >= 32768 && a2t1 <= a2ll {
		return s16(a2ll)
	}
	if a2t1 >= a2ul && a2t1 <= 32767 {
		return s16(a2ul)
	}
	return s16(a2t1)
}

// limd 把一阶系数限制到 ±(1-ε-a2)（标准 LIMD）。
func limd(a1t, a2p int) int {
	a1t1 := w16(a1t)
	a2p1 := w16(a2p)
	ome := 15360
	a1ul := (ome + 65536 - a2p1) & 0xFFFF
	a1ll := (a2p1 + 65536 - ome) & 0xFFFF
	if a1t1 >= 32768 && a1t1 <= a1ll {
		return s16(a1ll)
	}
	if a1t1 >= a1ul && a1t1 <= 32767 {
		return s16(a1ul)
	}
	return s16(a1t1)
}

// upb 更新六阶预测系数（标准 UPB；增益 ±1/128，泄漏 1/256）。
func upb(rate, u, b, dq int) int {
	bb := w16(b)
	dqmag := dq & 32767
	leak, param := 8, 65280
	if rate == 5 {
		leak, param = 9, 65408
	}
	ugb := 0
	if dqmag != 0 {
		ugb = 128
		if u != 0 {
			ugb = 65408
		}
	}
	bs := bb >> 15
	ulb := w16(65536 - (bb >> leak))
	if bs != 0 {
		ulb = w16(65536 - ((bb >> leak) + param))
	}
	ub := w16(ugb + ulb)
	return s16(bb + ub)
}

// trigb 迁移触发：tr=1 时清零（标准 TRIGB）。
func trigb(tr, ap int) int {
	if tr == 0 {
		return ap
	}
	return 0
}

// tone 部分频带信号检测（标准 TONE）。
func tone(a2p int) int {
	a2p1 := w16(a2p)
	if a2p1 >= 32768 && a2p1 < 53760 {
		return 1
	}
	return 0
}

// trans 迁移检测（标准 TRANS）。
func trans(td, yl, dq int) int {
	dqmag := dq & 32767
	ylint := yl >> 15
	ylfrac := (yl >> 10) & 31
	thr1 := (ylfrac + 32) << ylint
	thr2 := thr1
	if ylint > 9 {
		thr2 = 31744
	}
	dqthr := (thr2 + (thr2 >> 1)) >> 1
	if dqmag > dqthr && td == 1 {
		return 1
	}
	return 0
}

// xor 差信号符号与延迟差信号浮点字符号的异或（标准 XOR）。
func xor(dqn, dq int) int {
	dqs := (dq >> 15) & 1
	dqns := dqn >> 10
	return dqs ^ dqns
}

// decodeSample 按官方 G726_decode 的调用顺序处理一个 4-bit 码字，返回
// SR<<2 的 16-bit 线性 PCM（二补码回绕；G.726 输出本就定义在该域）。
func (st *state) decodeSample(i int) int {
	i &= 0xF

	// 4.2.6：预测器工作副本延迟一拍后计算信号估计。
	sr2 := st.sr1
	st.sr1 = st.sr0
	a2 := st.a2
	a1 := st.a1
	wa2 := fmult(a2, sr2)
	wa1 := fmult(a1, st.sr1)

	dq6 := st.dq5
	st.dq5 = st.dq4
	st.dq4 = st.dq3
	st.dq3 = st.dq2
	st.dq2 = st.dq1
	st.dq1 = st.dq0
	wb := [6]int{
		fmult(st.b[0], st.dq1),
		fmult(st.b[1], st.dq2),
		fmult(st.b[2], st.dq3),
		fmult(st.b[3], st.dq4),
		fmult(st.b[4], st.dq5),
		fmult(st.b[5], dq6),
	}

	se, sez := st.accum(wa1, wa2, wb)

	// 4.2.5/4.2.4：速度控制与当前量化步长。
	ap := st.ap
	al := ap
	if ap >= 256 {
		al = 64
	} else {
		al = ap >> 2
	}
	yl := st.yl
	y := st.mix(st.yu, yl, al)

	// 4.2.3：反量化。
	dqln, dqs := reconst32(i)
	dql := dqln + (y >> 2)
	dq := antilog(dql, dqs)

	// 4.2.7：迁移检测。
	td := st.tdr
	tr := trans(td, yl, dq)

	// 4.2.5：短期/长期平均。
	fi := fitab32[i]
	st.dms = st.filta(fi)
	st.dml = st.filtb(fi)

	// 4.2.4：快/慢步长乘子更新。
	wi := witab32[i]
	yut := st.filtd(wi, y)
	st.yu = limb(yut)
	st.yl = st.filte()

	// 4.2.6：pk 延迟与符号判定。
	pk2 := st.pk1
	st.pk1 = st.pk0
	pk0, sigpk := addc(dq, sez)
	st.pk0 = pk0

	// 4.2.6：重建信号与差信号浮点化。
	sr := addb(dq, se)
	st.sr0 = floatb(sr)
	st.dq0 = floata(dq)

	// 4.2.6：二阶/一阶系数更新与限幅。
	a2t := upa2(st.pk0, st.pk1, pk2, a2, a1, sigpk)
	a2p := limc(a2t)
	st.a2 = trigb(tr, a2p)

	a1t := upa1(st.pk0, st.pk1, a1, sigpk)
	a1p := limd(a1t, a2p)
	st.a1 = trigb(tr, a1p)

	// 4.2.7：音调检测与迁移触发。
	tdp := tone(a2p)
	st.tdr = trigb(tr, tdp)

	// 4.2.5：速度控制更新（tr=1 时 TRIGA 置 256）。
	ax := st.subtc(tdp)
	app := st.filtc(ax)
	st.ap = app
	if tr == 1 {
		st.ap = 256
	}

	// 4.2.6：六阶系数更新。
	u1 := xor(st.dq1, dq)
	st.b[0] = trigb(tr, upb(4, u1, st.b[0], dq))
	u2 := xor(st.dq2, dq)
	st.b[1] = trigb(tr, upb(4, u2, st.b[1], dq))
	u3 := xor(st.dq3, dq)
	st.b[2] = trigb(tr, upb(4, u3, st.b[2], dq))
	u4 := xor(st.dq4, dq)
	st.b[3] = trigb(tr, upb(4, u4, st.b[3], dq))
	u5 := xor(st.dq5, dq)
	st.b[4] = trigb(tr, upb(4, u5, st.b[4], dq))
	u6 := xor(dq6, dq)
	st.b[5] = trigb(tr, upb(4, u6, st.b[5], dq))

	// 4.2.8：SR 为 14-bit，左移两位输出 16-bit 线性 PCM。
	return s16(sr << 2)
}

// Packing 区分 G.726 负载的码字位序；两种方向互不兼容，必须显式选择。
type Packing int

const (
	// PackingRTP 为 RFC 3551 §4.5.4 方向：码字最低有效位对齐八位组最低
	// 有效位（little-endian / right-justified）。
	PackingRTP Packing = iota
	// PackingAAL2 为 ITU-T I.366.2 Annex E 方向：最早码字置于八位组最高
	// 有效位（big-endian / left-justified）。
	PackingAAL2
)

// String 实现 fmt.Stringer，便于日志输出打包方向。
func (p Packing) String() string {
	switch p {
	case PackingRTP:
		return "rtp"
	case PackingAAL2:
		return "aal2"
	default:
		return fmt.Sprintf("g726: 未知打包方向 %d", int(p))
	}
}

// 解码器常量：32 kbit/s、8 kHz 时钟、20 ms 帧 80 字节负载。
const (
	// BitRate 是本解码器支持的 G.726 码率，单位为 bit/s。
	BitRate = 32000
	// RTPClockRate 是 RFC 3551 为 G726-32 规定的 RTP 时间戳时钟，单位为 Hz。
	RTPClockRate = 8000
	// SampleRate 是解码后单声道 PCM 的采样率，单位为 Hz。
	SampleRate = 8000
	// Channels 是解码输出的声道数。
	Channels = 1
	// PayloadBytesPer20ms 是 20 ms 单声道帧的负载字节数（160 样本 × 4bit ÷ 8）。
	PayloadBytesPer20ms = 80
)

// Decoder 持有一条 32 kbit/s G.726 流的自适应状态，并把解码出的 s16le PCM
// 写入构造时提供的 writer。非并发安全。
type Decoder struct {
	packing Packing
	w       io.Writer
	st      *state
	err     error // sticky error：发生错误后固定，实例须废弃重建
	closed  bool
}

// NewDecoder 创建把 32 kbit/s G.726 裸负载解码为 8 kHz 单声道 s16le PCM 的
// 流式解码器。packing 指定负载码字位序（RTP 与 AAL2 方向相反，不能混用）；
// w 为 nil 或方向未知时返回错误；解码器不拥有也不会关闭 w。
func NewDecoder(packing Packing, w io.Writer) (*Decoder, error) {
	if w == nil {
		return nil, errors.New("g726: 输出 writer 为 nil")
	}
	switch packing {
	case PackingRTP, PackingAAL2:
	default:
		return nil, fmt.Errorf("g726: 未知打包方向 %d", int(packing))
	}
	return &Decoder{packing: packing, w: w, st: newState()}, nil
}

// Packing 返回解码器的负载打包方向。
func (d *Decoder) Packing() Packing { return d.packing }

// Write 解码一段不含 RTP 头的 G.726 负载并将 PCM 写入下游。每个输入字节
// 含两个完整码字，任意整字节长度（含单字节）均可输入；AAL2 每 1 ms 的
// 4-byte EDU 分帧由上游负责。空负载为 no-op，ADPCM 状态跨调用连续保留。
// 返回已消费的负载字节数。下游失败时状态已推进并固定保留错误（sticky），
// 调用方必须废弃实例；此时仍返回已消费的输入字节数。
func (d *Decoder) Write(payload []byte) (int, error) {
	if d.closed {
		return 0, ErrClosed
	}
	if d.err != nil {
		return 0, d.err
	}
	if len(payload) == 0 {
		return 0, nil
	}
	// 输出为每码字 2 字节；防止长度乘法溢出。
	if len(payload) > int(^uint(0)>>1)/4 {
		d.err = ErrPayloadTooLarge
		return 0, d.err
	}
	out := make([]byte, len(payload)*4)
	for i, b := range payload {
		var c1, c2 int
		if d.packing == PackingRTP {
			// RTP：低位 nibble 是更早的码字。
			c1, c2 = int(b&0xF), int(b>>4)
		} else {
			// AAL2：高位 nibble 是更早的码字。
			c1, c2 = int(b>>4), int(b&0xF)
		}
		p1 := d.st.decodeSample(c1)
		p2 := d.st.decodeSample(c2)
		out[i*4] = byte(p1)
		out[i*4+1] = byte(uint16(p1) >> 8)
		out[i*4+2] = byte(p2)
		out[i*4+3] = byte(uint16(p2) >> 8)
	}
	if n, err := d.w.Write(out); err != nil {
		d.err = fmt.Errorf("g726: 写入解码 PCM 失败: %w", err)
	} else if n != len(out) {
		d.err = fmt.Errorf("g726: 写入解码 PCM 失败: %w", io.ErrShortWrite)
	}
	if d.err != nil {
		return len(payload), d.err
	}
	return len(payload), nil
}

// Reset 清除自适应预测器与量化步长历史，以相同参数开始新流；writer 与
// 打包方向保持不变，正常关闭后也可重置。已发生下游错误时返回 sticky error，
// 不允许通过 Reset 复活损坏的实例。
func (d *Decoder) Reset() error {
	if d.err != nil {
		return d.err
	}
	d.st = newState()
	d.closed = false
	return nil
}

// Close 结束当前流但不关闭下游 writer。G.726 无残帧需要冲刷；重复调用
// 返回 nil，首次关闭时若已有 sticky error 则返回该错误。
func (d *Decoder) Close() error {
	if d.closed {
		return nil
	}
	d.closed = true
	return d.err
}
