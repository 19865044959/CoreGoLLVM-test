// A02: 浮点 ABI 矩阵（P0，covers [L17,L11]）——w01 只打整数参数，浮点参数/返回/寄存器
// 保活全空白。按项目 ABI 的 8 个浮点参数寄存器（amd64 XMM0–7 / arm64 V0–7）设计边界：
// float64 参数 1/2/3/4/8/16 个（f8=刚满，f16=溢出 8 个栈传；stock amd64 实际有 15 个
// fp 参数寄存器、f16 也全在寄存器——校验是位模式的、不依赖具体分配，边界两侧都被覆盖）。
//
// 覆盖形态：
//   - float64+int+*node 混排（跨寄存器类；mixed 让指针溢出到栈传参区、interleave 让
//     整数溢出到栈传参区——栈传参区的指针栈图两种排布都打）；
//   - float32 参数（4 连 + 与 int/指针混排）；
//   - float 返回值 1/2/4 个 + 混合返回 (float64,int64,*node,float64) + 聚合返回
//     struct{a,b float64; p *node}（字段拆进返回寄存器）+ 聚合参数 byval 字段拆分；
//   - 特殊位模式常量表：±0、最小次正规、±Inf、不同 payload 的 qNaN、2^53/2^53+1/2^63、
//     0.1 等（数学值经参数/返回往返，位模式必须逐位保持）；
//   - float64↔int64、float64↔float32 转换边界（表驱动独立期望：截断/饱和/舍入）；
//   - volatile 计算中间值跨 GC（callee 内无调用窗口累计，GC 前后位模式自比对）；
//   - 脏栈铺垫（每 shape 调用前按 seed 抖动深度递归，改帧布局）。
//
// 每个 noinline 函数体内先 runtime.GC() 再逐参数 math.Float64bits/Float32bits 精确校验
// 并校验指针参数 canary；返回值在调用方经 GC 后再逐位校验。崩溃/位失配即命中。
package main

import (
	"fmt"
	"math"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const (
	scenario  = "a02_fp_abi_matrix"
	nodeCount = 16
	dirtyMax  = 48 // 脏栈铺垫最大深度（抖动 0..dirtyMax*2）
	volatileN = 32 // volatile 累计迭代数
)

type node struct {
	id  int64
	v   int64
	tag string
	_   int64
}

// nodeMagic 由 id 唯一决定 canary：对象一旦被回收/复用即失配。
func nodeMagic(id int64) int64 {
	return int64(uint64(id)*0x9E3779B97F4A7C15 + 0x2545F4914F6CDD1D)
}

var (
	gSeed    uint64
	beats    int64
	gcCycles int64
	started  int64
	finished int64
)

func failf(format string, args ...interface{}) {
	fmt.Printf("FAIL: "+format+"\n", args...)
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	fmt.Fprintf(os.Stderr, "%s", buf[:n])
	os.Exit(1)
}

func envInt(key string, def, min, max int) int {
	s := os.Getenv(key)
	if s == "" {
		return def
	}
	v, err := strconv.Atoi(s)
	if err != nil || v < min {
		return def
	}
	if v > max {
		return max
	}
	return v
}

func envSeed(def uint64) uint64 {
	s := os.Getenv("UAF_SEED")
	if s == "" {
		return def
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil || v == 0 {
		return def
	}
	return v
}

func setupCrashOutput() {
	p := os.Getenv("STRESS_CRASH_FILE")
	if p == "" {
		return
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	_ = debug.SetCrashOutput(f, debug.CrashOptions{})
}

// fpArgRegs 按项目 ABI 返回浮点参数寄存器个数（amd64=8：XMM0–7；arm64=8：V0–7）。
func fpArgRegs() int {
	return 8
}

// intArgRegs 按 GOARCH 返回整数参数寄存器个数（与 w01 同口径）。
func intArgRegs() int {
	switch runtime.GOARCH {
	case "amd64":
		return 6
	case "arm64":
		return 8
	default:
		return 8
	}
}

// bitsFor 由 seed/id 派生确定性位模式（可能是任意浮点位模式，校验是位级的）。
func bitsFor(seed uint64, id int64) uint64 {
	x := seed*0x9E3779B97F4A7C15 + uint64(id)*0x2545F4914F6CDD1D + 0x5EED5EED
	x ^= x >> 31
	x *= 0xBF58476D1CE4E5B9
	x ^= x >> 27
	return x
}

// f64For/f32For 由 seed/id 派生参数位模式。
func f64For(seed uint64, id int64) float64 {
	return math.Float64frombits(bitsFor(seed, id))
}

func f32For(seed uint64, id int64) float32 {
	return math.Float32frombits(uint32(bitsFor(seed, id)))
}

// chkF64 逐位校验一个 float64 参数（noinline：防内联桩掩盖 ABI 边界）。
//
//go:noinline
func chkF64(shape string, i int, seed uint64, f float64) int64 {
	got := math.Float64bits(f)
	want := bitsFor(seed, int64(i)*7+3)
	if got != want {
		failf("phase=fp shape=%s arg=%d seed=%d goarch=%s gomaxprocs=%d: bits=%016x want=%016x",
			shape, i, gSeed, runtime.GOARCH, runtime.GOMAXPROCS(0), got, want)
	}
	return int64(got)
}

//go:noinline
func chkF32(shape string, i int, seed uint64, f float32) int64 {
	got := math.Float32bits(f)
	want := uint32(bitsFor(seed, int64(i)*13+9))
	if got != want {
		failf("phase=fp shape=%s arg=%d seed=%d goarch=%s gomaxprocs=%d: bits=%08x want=%08x",
			shape, i, gSeed, runtime.GOARCH, runtime.GOMAXPROCS(0), got, want)
	}
	return int64(got)
}

//go:noinline
func chkI64(shape string, i int, seed uint64, v int64) int64 {
	want := int64(bitsFor(seed, int64(i)*11+5))
	if v != want {
		failf("phase=fp shape=%s arg=%d seed=%d goarch=%s gomaxprocs=%d: int=%d want=%d",
			shape, i, gSeed, runtime.GOARCH, runtime.GOMAXPROCS(0), v, want)
	}
	return v
}

//go:noinline
func validateNode(n *node, shape string, idx int) int64 {
	if n == nil {
		failf("phase=fp shape=%s arg=%d seed=%d goarch=%s: nil node parameter",
			shape, idx, gSeed, runtime.GOARCH)
	}
	want := nodeMagic(n.id)
	if n.v != want || n.tag != "a02" {
		failf("phase=fp shape=%s arg=%d seed=%d goarch=%s: node id=%d tag=%q v=%d want_v=%d (canary mismatch)",
			shape, idx, gSeed, runtime.GOARCH, n.id, n.tag, n.v, want)
	}
	return n.v
}

// ---------- float64 参数边界：1/2/3/4/8/16 个（XMM0–7 刚满/溢出栈传） ----------

//go:noinline
func fpF1(seed uint64, f0 float64) int64 {
	runtime.GC()
	return chkF64("f1", 0, seed, f0)
}

//go:noinline
func fpF2(seed uint64, f0, f1 float64) int64 {
	runtime.GC()
	return chkF64("f2", 0, seed, f0) + chkF64("f2", 1, seed, f1)
}

//go:noinline
func fpF3(seed uint64, f0, f1, f2 float64) int64 {
	runtime.GC()
	return chkF64("f3", 0, seed, f0) + chkF64("f3", 1, seed, f1) + chkF64("f3", 2, seed, f2)
}

//go:noinline
func fpF4(seed uint64, f0, f1, f2, f3 float64) int64 {
	runtime.GC()
	return chkF64("f4", 0, seed, f0) + chkF64("f4", 1, seed, f1) +
		chkF64("f4", 2, seed, f2) + chkF64("f4", 3, seed, f3)
}

// fpF8：恰好 8 个浮点参数——项目 ABI 的浮点参数寄存器（XMM0–7/V0–7）刚好打满。
//
//go:noinline
func fpF8(seed uint64, f0, f1, f2, f3, f4, f5, f6, f7 float64) int64 {
	runtime.GC()
	return chkF64("f8", 0, seed, f0) + chkF64("f8", 1, seed, f1) +
		chkF64("f8", 2, seed, f2) + chkF64("f8", 3, seed, f3) +
		chkF64("f8", 4, seed, f4) + chkF64("f8", 5, seed, f5) +
		chkF64("f8", 6, seed, f6) + chkF64("f8", 7, seed, f7)
}

// fpF16：16 个浮点参数——8 个寄存器 + 8 个溢出栈传（项目 ABI 边界两侧）。
//
//go:noinline
func fpF16(seed uint64, f0, f1, f2, f3, f4, f5, f6, f7, f8, f9, f10, f11, f12, f13, f14, f15 float64) int64 {
	runtime.GC()
	return chkF64("f16", 0, seed, f0) + chkF64("f16", 1, seed, f1) +
		chkF64("f16", 2, seed, f2) + chkF64("f16", 3, seed, f3) +
		chkF64("f16", 4, seed, f4) + chkF64("f16", 5, seed, f5) +
		chkF64("f16", 6, seed, f6) + chkF64("f16", 7, seed, f7) +
		chkF64("f16", 8, seed, f8) + chkF64("f16", 9, seed, f9) +
		chkF64("f16", 10, seed, f10) + chkF64("f16", 11, seed, f11) +
		chkF64("f16", 12, seed, f12) + chkF64("f16", 13, seed, f13) +
		chkF64("f16", 14, seed, f14) + chkF64("f16", 15, seed, f15)
}

// ---------- 混排：float64+int+*node 跨寄存器类 ----------

// fpMixed：8 浮点（XMM 打满）+ 6 整数（整数寄存器打满）+ 3 指针（溢出到栈传参区，
// 指针 canary 走栈传参区的栈图）。
//
//go:noinline
func fpMixed(seed uint64, f0, f1, f2, f3, f4, f5, f6, f7 float64,
	i0, i1, i2, i3, i4, i5 int64, p0, p1, p2 *node) int64 {
	runtime.GC()
	s := chkF64("mixed", 0, seed, f0) + chkF64("mixed", 1, seed, f1) +
		chkF64("mixed", 2, seed, f2) + chkF64("mixed", 3, seed, f3) +
		chkF64("mixed", 4, seed, f4) + chkF64("mixed", 5, seed, f5) +
		chkF64("mixed", 6, seed, f6) + chkF64("mixed", 7, seed, f7)
	s += chkI64("mixed", 0, seed, i0) + chkI64("mixed", 1, seed, i1) + chkI64("mixed", 2, seed, i2) +
		chkI64("mixed", 3, seed, i3) + chkI64("mixed", 4, seed, i4) + chkI64("mixed", 5, seed, i5)
	return s + validateNode(p0, "mixed", 0) + validateNode(p1, "mixed", 1) + validateNode(p2, "mixed", 2)
}

// fpInterleave：跨类交错排布（f,i,p 交替）——整数类 9 个值，最后 3 个整数溢出到栈传参区
// （指针留在整数寄存器里），与 fpMixed（指针溢出）互补。
//
//go:noinline
func fpInterleave(seed uint64,
	f0 float64, i0 int64, p0 *node, f1 float64, i1 int64, p1 *node,
	f2 float64, i2 int64, p2 *node, f3, f4, f5, f6, f7 float64,
	i3, i4, i5 int64) int64 {
	runtime.GC()
	s := chkF64("interleave", 0, seed, f0) + chkF64("interleave", 1, seed, f1) +
		chkF64("interleave", 2, seed, f2) + chkF64("interleave", 3, seed, f3) +
		chkF64("interleave", 4, seed, f4) + chkF64("interleave", 5, seed, f5) +
		chkF64("interleave", 6, seed, f6) + chkF64("interleave", 7, seed, f7)
	s += chkI64("interleave", 0, seed, i0) + chkI64("interleave", 1, seed, i1) +
		chkI64("interleave", 2, seed, i2) + chkI64("interleave", 3, seed, i3) +
		chkI64("interleave", 4, seed, i4) + chkI64("interleave", 5, seed, i5)
	return s + validateNode(p0, "interleave", 0) + validateNode(p1, "interleave", 1) +
		validateNode(p2, "interleave", 2)
}

// ---------- float32 ----------

//go:noinline
func fpF32x4(seed uint64, a, b, c, d float32) int64 {
	runtime.GC()
	return chkF32("f32x4", 0, seed, a) + chkF32("f32x4", 1, seed, b) +
		chkF32("f32x4", 2, seed, c) + chkF32("f32x4", 3, seed, d)
}

//go:noinline
func fpF32mix(seed uint64, f0, f1 float32, i int64, p *node) int64 {
	runtime.GC()
	return chkF32("f32mix", 0, seed, f0) + chkF32("f32mix", 1, seed, f1) +
		chkI64("f32mix", 0, seed, i) + validateNode(p, "f32mix", 0)
}

// ---------- 聚合：struct{a,b float64; p *node} 进寄存器字段拆分 ----------

type fpAgg struct {
	a, b float64
	p    *node
}

//go:noinline
func fpAggByval(seed uint64, ag fpAgg) int64 {
	runtime.GC()
	return chkF64("agg", 0, seed, ag.a) + chkF64("agg", 1, seed, ag.b) +
		validateNode(ag.p, "agg", 0)
}

//go:noinline
func fpAggRet(seed uint64, a, b float64, p *node) fpAgg {
	runtime.GC()
	chkF64("aggret", 0, seed, a)
	chkF64("aggret", 1, seed, b)
	validateNode(p, "aggret", 0)
	return fpAgg{a: a, b: b, p: p}
}

// ---------- float 返回值：1/2/4 个 + 混合返回 ----------

//go:noinline
func fpRetF1(seed uint64) float64 {
	runtime.GC()
	f := f64For(seed, 101)
	runtime.GC() // 返回值在 callee 内跨 GC
	return f
}

//go:noinline
func fpRetF2(seed uint64) (float64, float64) {
	runtime.GC()
	return f64For(seed, 111), f64For(seed, 112)
}

//go:noinline
func fpRetF4(seed uint64) (f0, f1, f2, f3 float64) {
	runtime.GC()
	f0 = f64For(seed, 121)
	f1 = f64For(seed, 122)
	f2 = f64For(seed, 123)
	f3 = f64For(seed, 124)
	runtime.GC()
	return
}

//go:noinline
func fpRetMix(seed uint64, a, b float64, p *node) (float64, int64, *node, float64) {
	runtime.GC()
	chkF64("retmix", 0, seed, a)
	chkF64("retmix", 1, seed, b)
	validateNode(p, "retmix", 0)
	return f64For(seed, 201), int64(bitsFor(seed, 202)), p, f64For(seed, 203)
}

// ---------- 特殊位模式常量表（NaN payload / ±0 / 次正规 / 边界值） ----------

var f64Patterns = []uint64{
	0x0000000000000000, // +0
	0x8000000000000000, // -0
	0x0000000000000001, // 最小次正规
	0x000FFFFFFFFFFFFF, // 最大次正规
	0x0010000000000000, // 最小正规
	0x7FEFFFFFFFFFFFFF, // 最大正规
	0x7FF0000000000000, // +Inf
	0xFFF0000000000000, // -Inf
	0x7FF8000000000001, // qNaN payload 1
	0x7FF8000000000002, // qNaN payload 2
	0xFFF8000000000001, // 负 qNaN
	0x4340000000000000, // 2^53
	0x4340000000000001, // 2^53 处 1ulp=+2
	0x43E0000000000000, // 2^63
	0x3FF0000000000000, // 1.0
	0x3FB999999999999A, // 0.1
}

var f32Patterns = []uint32{
	0x00000000, // +0
	0x80000000, // -0
	0x00000001, // 最小次正规
	0x007FFFFF, // 最大次正规
	0x00800000, // 最小正规
	0x7F7FFFFF, // 最大正规
	0x7F800000, // +Inf
	0xFF800000, // -Inf
	0x7FC00001, // qNaN payload 1
	0x7FC00002, // qNaN payload 2
	0x4B000000, // 2^23
	0x4B000001, // 2^23+1
	0x3F800000, // 1.0
	0x3DCCCCCD, // 0.1
	0x3F000000, // 0.5
	0xBF000000, // -0.5
}

// fpSpec16：16 个 float64 参数全部取特殊位模式常量——数学值跨参数/GC 往返位模式逐位保持。
//
//go:noinline
func fpSpec16(seed uint64, f0, f1, f2, f3, f4, f5, f6, f7, f8, f9, f10, f11, f12, f13, f14, f15 float64) int64 {
	runtime.GC()
	off := int(seed % uint64(len(f64Patterns)))
	var s int64
	for i, f := range []float64{f0, f1, f2, f3, f4, f5, f6, f7, f8, f9, f10, f11, f12, f13, f14, f15} {
		got := math.Float64bits(f)
		want := f64Patterns[(i+off)%len(f64Patterns)]
		if got != want {
			failf("phase=fp shape=spec16 arg=%d seed=%d goarch=%s gomaxprocs=%d: bits=%016x want=%016x (常量位模式丢失)",
				i, gSeed, runtime.GOARCH, runtime.GOMAXPROCS(0), got, want)
		}
		s += int64(got)
	}
	return s
}

//go:noinline
func fpSpecF32x4(seed uint64, a, b, c, d float32) int64 {
	runtime.GC()
	off := int(seed % uint64(len(f32Patterns)))
	var s int64
	for i, f := range []float32{a, b, c, d} {
		got := math.Float32bits(f)
		want := f32Patterns[(i+off)%len(f32Patterns)]
		if got != want {
			failf("phase=fp shape=specF32 arg=%d seed=%d goarch=%s gomaxprocs=%d: bits=%08x want=%08x (常量位模式丢失)",
				i, gSeed, runtime.GOARCH, runtime.GOMAXPROCS(0), got, want)
		}
		s += int64(got)
	}
	return s
}

// ---------- float64↔int64 / float64↔float32 转换边界（表驱动独立期望） ----------

type convWant struct {
	wantI    int64
	wantBack uint64 // float64(int64(in)) 的位模式
	wantF32  uint32 // float32(in) 的位模式
}

// convTable 由编译期常量构造：截断向零 / 超范围饱和（amd64 cvttsd2si、arm64 fcvtzs
// 均饱和到 INT64_MIN）/ 舍入到最近偶——全部 IEEE 确定性语义。
var convTable = []struct {
	in   uint64
	want convWant
}{
	{0x0000000000000000, convWant{0, 0x0000000000000000, 0x00000000}},         // +0
	{0x8000000000000000, convWant{0, 0x0000000000000000, 0x80000000}},         // -0
	{0x3FE0000000000000, convWant{0, 0x0000000000000000, 0x3F000000}},         // 0.5 → 0
	{0xBFE0000000000000, convWant{0, 0x0000000000000000, 0xBF000000}},         // -0.5 → 0
	{0x3FB999999999999A, convWant{0, 0x0000000000000000, 0x3DCCCCCD}},         // 0.1 → 0
	{0x3FF0000000000000, convWant{1, 0x3FF0000000000000, 0x3F800000}},         // 1.0
	{0x4340000000000000, convWant{1 << 53, 0x4340000000000000, 0x5A000000}},   // 2^53
	{0x4340000000000001, convWant{1<<53 + 2, 0x4340000000000001, 0x5A000000}}, // 2^53+1ulp(=+2) → 2^53+2
	{0xC340000000000000, convWant{-(1 << 53), 0xC340000000000000, 0xDA000000}},
	{0x43E0000000000000, convWant{math.MinInt64, 0xC3E0000000000000, 0x5F000000}},      // 2^63 饱和 INT64_MIN
	{0xC3E0000000000000, convWant{math.MinInt64, 0xC3E0000000000000, 0xDF000000}},      // -2^63 精确
	{0x43DFFFFFFFFFFFFF, convWant{0x7FFFFFFFFFFFFC00, 0x43DFFFFFFFFFFFFF, 0x5F000000}}, // 2^63-1024
}

func convWantFor(bits uint64) (convWant, bool) {
	for _, e := range convTable {
		if e.in == bits {
			return e.want, true
		}
	}
	return convWant{}, false
}

func f32PatternHit(bits uint32) bool {
	for _, p := range f32Patterns {
		if p == bits {
			return true
		}
	}
	return false
}

// fpConv：输入来自 convTable（表驱动独立期望），callee 内 GC 后逐转换断言。
// 输入校验即查表（不在表中的位模式直接 FAIL）；转换结果与表驱动期望逐位对照。
//
//go:noinline
func fpConv(seed uint64, in float64, s32 float32) int64 {
	runtime.GC()
	w, ok := convWantFor(math.Float64bits(in))
	if !ok {
		failf("phase=fp shape=conv seed=%d goarch=%s gomaxprocs=%d: input bits=%016x not in convTable",
			gSeed, runtime.GOARCH, runtime.GOMAXPROCS(0), math.Float64bits(in))
	}
	if !f32PatternHit(math.Float32bits(s32)) {
		failf("phase=fp shape=conv seed=%d goarch=%s: s32 bits=%08x not in f32Patterns",
			gSeed, runtime.GOARCH, math.Float32bits(s32))
	}
	i := int64(in)
	if i != w.wantI {
		failf("phase=fp shape=conv seed=%d goarch=%s gomaxprocs=%d: int64(bits=%016x)=%d want=%d",
			gSeed, runtime.GOARCH, runtime.GOMAXPROCS(0), math.Float64bits(in), i, w.wantI)
	}
	back := float64(i)
	if math.Float64bits(back) != w.wantBack {
		failf("phase=fp shape=conv seed=%d goarch=%s: float64(int64)=%016x want=%016x",
			gSeed, runtime.GOARCH, math.Float64bits(back), w.wantBack)
	}
	f32 := float32(in)
	if math.Float32bits(f32) != w.wantF32 {
		failf("phase=fp shape=conv seed=%d goarch=%s: float32=%08x want=%08x",
			gSeed, runtime.GOARCH, math.Float32bits(f32), w.wantF32)
	}
	// float32→float64 精确加宽（f32 全体可精确表示于 f64）：计入 checksum，与调用方期望对照。
	d64 := float64(s32)
	return i ^ int64(math.Float64bits(back)) ^ int64(math.Float32bits(f32)) ^ int64(math.Float64bits(d64))
}

// ---------- volatile 计算中间值跨 GC ----------

// fpVolatile：callee 内无调用窗口累计（中间值活在寄存器/栈槽），GC 前后位模式自比对。
// 参数限定为小整数派生的有限值（NaN/Inf 的传播位模式跨架构不保证一致）。
//
//go:noinline
func fpVolatile(seed uint64, f0, f1, f2, f3 float64) int64 {
	runtime.GC()
	s := f0 + f1*0.5
	for j := 0; j < volatileN; j++ {
		s = s*0.5 + f2
	}
	snap := math.Float64bits(s)
	runtime.GC() // 中间值跨 GC：GC 不得破坏浮点寄存器/栈槽
	if math.Float64bits(s) != snap {
		failf("phase=fp shape=volatile seed=%d goarch=%s gomaxprocs=%d: intermediate corrupted across GC bits=%016x want=%016x",
			gSeed, runtime.GOARCH, runtime.GOMAXPROCS(0), math.Float64bits(s), snap)
	}
	s += f3
	return int64(math.Float64bits(s))
}

// ---------- 脏栈铺垫：深度抖动递归（每帧指针槽 + 浮点槽）改帧布局 ----------

// dirtyStack 递归 depth 层，每帧持 2 个指针槽 + 1 个浮点槽并在 unwind 时校验；
// 返回后当前 goroutine 栈可能已增长/收缩，后续 shape 帧布局随之改变。
//
//go:noinline
func dirtyStack(seed uint64, r int64, depth int, w *worker) int64 {
	slot := [2]*node{w.nodes[(int(r)+depth)%nodeCount], w.nodes[(int(r)+depth+5)%nodeCount]}
	fl := f64For(seed, r*1000+int64(depth))
	if depth <= 0 {
		validateNode(slot[0], "dirty", 0)
		validateNode(slot[1], "dirty", 1)
		return int64(math.Float64bits(fl))
	}
	s := dirtyStack(seed, r, depth-1, w)
	validateNode(slot[0], "dirty.unwind", 0)
	validateNode(slot[1], "dirty.unwind", 1)
	return int64(math.Float64bits(fl)) + s
}

// ---------- shape 矩阵 ----------

type shape struct {
	name string
	run  func(w *worker, r int64) (got, want int64)
}

var shapes = []shape{
	{"f1", shapeF1},
	{"f2", shapeF2},
	{"f3", shapeF3},
	{"f4", shapeF4},
	{"f8", shapeF8},
	{"f16", shapeF16},
	{"mixed", shapeMixed},
	{"interleave", shapeInterleave},
	{"f32x4", shapeF32x4},
	{"f32mix", shapeF32mix},
	{"aggByval", shapeAggByval},
	{"aggRet", shapeAggRet},
	{"retF1", shapeRetF1},
	{"retF2", shapeRetF2},
	{"retF4", shapeRetF4},
	{"retMix", shapeRetMix},
	{"spec16", shapeSpec16},
	{"specF32", shapeSpecF32},
	{"conv", shapeConv},
	{"volatile", shapeVolatile},
}

func wantSumF64(seed uint64, n int) int64 {
	var s int64
	for i := 0; i < n; i++ {
		s += int64(bitsFor(seed, int64(i)*7+3))
	}
	return s
}

func wantSumI64(seed uint64, n int) int64 {
	var s int64
	for i := 0; i < n; i++ {
		s += int64(bitsFor(seed, int64(i)*11+5))
	}
	return s
}

func wantNodeSum(w *worker, idxs ...int) int64 {
	var s int64
	for _, i := range idxs {
		s += w.nodes[i].v
	}
	return s
}

func shapeF1(w *worker, r int64) (int64, int64) {
	seed := w.seed
	return fpF1(seed, f64For(seed, 3)), int64(bitsFor(seed, 3))
}

func shapeF2(w *worker, r int64) (int64, int64) {
	seed := w.seed
	return fpF2(seed, f64For(seed, 3), f64For(seed, 10)), wantSumF64(seed, 2)
}

func shapeF3(w *worker, r int64) (int64, int64) {
	seed := w.seed
	return fpF3(seed, f64For(seed, 3), f64For(seed, 10), f64For(seed, 17)), wantSumF64(seed, 3)
}

func shapeF4(w *worker, r int64) (int64, int64) {
	seed := w.seed
	return fpF4(seed, f64For(seed, 3), f64For(seed, 10), f64For(seed, 17), f64For(seed, 24)), wantSumF64(seed, 4)
}

func shapeF8(w *worker, r int64) (int64, int64) {
	seed := w.seed
	return fpF8(seed,
		f64For(seed, 3), f64For(seed, 10), f64For(seed, 17), f64For(seed, 24),
		f64For(seed, 31), f64For(seed, 38), f64For(seed, 45), f64For(seed, 52)), wantSumF64(seed, 8)
}

func shapeF16(w *worker, r int64) (int64, int64) {
	seed := w.seed
	return fpF16(seed,
		f64For(seed, 3), f64For(seed, 10), f64For(seed, 17), f64For(seed, 24),
		f64For(seed, 31), f64For(seed, 38), f64For(seed, 45), f64For(seed, 52),
		f64For(seed, 59), f64For(seed, 66), f64For(seed, 73), f64For(seed, 80),
		f64For(seed, 87), f64For(seed, 94), f64For(seed, 101), f64For(seed, 108)), wantSumF64(seed, 16)
}

func shapeMixed(w *worker, r int64) (int64, int64) {
	seed := w.seed
	got := fpMixed(seed,
		f64For(seed, 3), f64For(seed, 10), f64For(seed, 17), f64For(seed, 24),
		f64For(seed, 31), f64For(seed, 38), f64For(seed, 45), f64For(seed, 52),
		int64(bitsFor(seed, 5)), int64(bitsFor(seed, 16)), int64(bitsFor(seed, 27)),
		int64(bitsFor(seed, 38)), int64(bitsFor(seed, 49)), int64(bitsFor(seed, 60)),
		w.nodes[0], w.nodes[1], w.nodes[2])
	want := wantSumF64(seed, 8) + wantSumI64(seed, 6) + wantNodeSum(w, 0, 1, 2)
	return got, want
}

func shapeInterleave(w *worker, r int64) (int64, int64) {
	seed := w.seed
	got := fpInterleave(seed,
		f64For(seed, 3), int64(bitsFor(seed, 5)), w.nodes[0],
		f64For(seed, 10), int64(bitsFor(seed, 16)), w.nodes[1],
		f64For(seed, 17), int64(bitsFor(seed, 27)), w.nodes[2],
		f64For(seed, 24), f64For(seed, 31), f64For(seed, 38), f64For(seed, 45), f64For(seed, 52),
		int64(bitsFor(seed, 38)), int64(bitsFor(seed, 49)), int64(bitsFor(seed, 60)))
	want := wantSumF64(seed, 8) + wantSumI64(seed, 6) + wantNodeSum(w, 0, 1, 2)
	return got, want
}

func shapeF32x4(w *worker, r int64) (int64, int64) {
	seed := w.seed
	got := fpF32x4(seed, f32For(seed, 9), f32For(seed, 22), f32For(seed, 35), f32For(seed, 48))
	var want int64
	for i := 0; i < 4; i++ {
		want += int64(uint32(bitsFor(seed, int64(i)*13+9)))
	}
	return got, want
}

func shapeF32mix(w *worker, r int64) (int64, int64) {
	seed := w.seed
	got := fpF32mix(seed, f32For(seed, 9), f32For(seed, 22), int64(bitsFor(seed, 5)), w.nodes[3])
	want := int64(uint32(bitsFor(seed, 9))) + int64(uint32(bitsFor(seed, 22))) +
		int64(bitsFor(seed, 5)) + w.nodes[3].v
	return got, want
}

func shapeAggByval(w *worker, r int64) (int64, int64) {
	seed := w.seed
	ag := fpAgg{a: f64For(seed, 3), b: f64For(seed, 10), p: w.nodes[4]}
	return fpAggByval(seed, ag), wantSumF64(seed, 2) + w.nodes[4].v
}

func shapeAggRet(w *worker, r int64) (int64, int64) {
	seed := w.seed
	a := f64For(seed, 3)
	b := f64For(seed, 10)
	p := w.nodes[5]
	ag := fpAggRet(seed, a, b, p)
	runtime.GC() // 聚合返回在调用方跨 GC 后仍须位级完好
	if math.Float64bits(ag.a) != bitsFor(seed, 3) || math.Float64bits(ag.b) != bitsFor(seed, 10) {
		failf("phase=fp shape=aggRet worker=%d round=%d seed=%d: returned aggregate bits corrupted a=%016x b=%016x",
			w.id, r, gSeed, math.Float64bits(ag.a), math.Float64bits(ag.b))
	}
	if ag.p != p {
		failf("phase=fp shape=aggRet worker=%d round=%d seed=%d: returned pointer identity lost", w.id, r, gSeed)
	}
	got := validateNode(ag.p, "aggRet.ret", 0)
	return int64(bitsFor(seed, 3)) + int64(bitsFor(seed, 10)) + got, wantSumF64(seed, 2) + p.v
}

func shapeRetF1(w *worker, r int64) (int64, int64) {
	seed := w.seed
	f := fpRetF1(seed)
	runtime.GC()
	if math.Float64bits(f) != bitsFor(seed, 101) {
		failf("phase=fp shape=retF1 worker=%d round=%d seed=%d: returned bits=%016x want=%016x",
			w.id, r, gSeed, math.Float64bits(f), bitsFor(seed, 101))
	}
	return int64(math.Float64bits(f)), int64(bitsFor(seed, 101))
}

func shapeRetF2(w *worker, r int64) (int64, int64) {
	seed := w.seed
	a, b := fpRetF2(seed)
	runtime.GC()
	if math.Float64bits(a) != bitsFor(seed, 111) || math.Float64bits(b) != bitsFor(seed, 112) {
		failf("phase=fp shape=retF2 worker=%d round=%d seed=%d: returned bits corrupted", w.id, r, gSeed)
	}
	return int64(math.Float64bits(a)) + int64(math.Float64bits(b)),
		int64(bitsFor(seed, 111)) + int64(bitsFor(seed, 112))
}

func shapeRetF4(w *worker, r int64) (int64, int64) {
	seed := w.seed
	a, b, c, d := fpRetF4(seed)
	runtime.GC()
	var got int64
	for i, f := range []float64{a, b, c, d} {
		want := bitsFor(seed, int64(121+i))
		if math.Float64bits(f) != want {
			failf("phase=fp shape=retF4 worker=%d round=%d seed=%d: ret[%d] bits=%016x want=%016x",
				w.id, r, gSeed, i, math.Float64bits(f), want)
		}
		got += int64(math.Float64bits(f))
	}
	var want int64
	for i := 0; i < 4; i++ {
		want += int64(bitsFor(seed, int64(121+i)))
	}
	return got, want
}

func shapeRetMix(w *worker, r int64) (int64, int64) {
	seed := w.seed
	a := f64For(seed, 3)
	b := f64For(seed, 10)
	p := w.nodes[6]
	fa, i, pa, fb := fpRetMix(seed, a, b, p)
	runtime.GC() // 混合返回在调用方跨 GC
	if math.Float64bits(fa) != bitsFor(seed, 201) || math.Float64bits(fb) != bitsFor(seed, 203) {
		failf("phase=fp shape=retMix worker=%d round=%d seed=%d: returned float bits corrupted", w.id, r, gSeed)
	}
	if i != int64(bitsFor(seed, 202)) {
		failf("phase=fp shape=retMix worker=%d round=%d seed=%d: returned int=%d want=%d", w.id, r, gSeed, i, int64(bitsFor(seed, 202)))
	}
	if pa != p {
		failf("phase=fp shape=retMix worker=%d round=%d seed=%d: returned pointer identity lost", w.id, r, gSeed)
	}
	got := int64(math.Float64bits(fa)) + i + validateNode(pa, "retMix.ret", 0) + int64(math.Float64bits(fb))
	want := int64(bitsFor(seed, 201)) + int64(bitsFor(seed, 202)) + p.v + int64(bitsFor(seed, 203))
	return got, want
}

func shapeSpec16(w *worker, r int64) (int64, int64) {
	seed := w.seed
	off := int(seed % uint64(len(f64Patterns)))
	fs := make([]float64, 16)
	for i := range fs {
		fs[i] = math.Float64frombits(f64Patterns[(i+off)%len(f64Patterns)])
	}
	got := fpSpec16(seed, fs[0], fs[1], fs[2], fs[3], fs[4], fs[5], fs[6], fs[7],
		fs[8], fs[9], fs[10], fs[11], fs[12], fs[13], fs[14], fs[15])
	var want int64
	for _, f := range fs {
		want += int64(math.Float64bits(f))
	}
	return got, want
}

func shapeSpecF32(w *worker, r int64) (int64, int64) {
	seed := w.seed
	off := int(seed % uint64(len(f32Patterns)))
	fs := make([]float32, 4)
	for i := range fs {
		fs[i] = math.Float32frombits(f32Patterns[(i+off)%len(f32Patterns)])
	}
	got := fpSpecF32x4(seed, fs[0], fs[1], fs[2], fs[3])
	var want int64
	for _, f := range fs {
		want += int64(math.Float32bits(f))
	}
	return got, want
}

func shapeConv(w *worker, r int64) (int64, int64) {
	seed := w.seed
	idx := int(r+int64(seed%uint64(len(convTable)))) % len(convTable)
	in := math.Float64frombits(convTable[idx].in)
	s32 := math.Float32frombits(f32Patterns[idx%len(f32Patterns)])
	got := fpConv(seed, in, s32)
	cw, _ := convWantFor(convTable[idx].in)
	want := cw.wantI ^ int64(cw.wantBack) ^ int64(cw.wantF32) ^ int64(math.Float64bits(float64(s32)))
	return got, want
}

func shapeVolatile(w *worker, r int64) (int64, int64) {
	seed := w.seed
	// 有限值：小整数派生（跨架构 IEEE 确定性）。
	f0 := float64(int64(bitsFor(seed, 3)%1000)) / 8
	f1 := float64(int64(bitsFor(seed, 10)%1000)) / 8
	f2 := float64(int64(bitsFor(seed, 17)%1000)) / 16
	f3 := float64(int64(bitsFor(seed, 24)%1000)) / 32
	got := fpVolatile(seed, f0, f1, f2, f3)
	s := f0 + f1*0.5
	for j := 0; j < volatileN; j++ {
		s = s*0.5 + f2
	}
	s += f3
	want := int64(math.Float64bits(s))
	return got, want
}

// ---------- worker / harness ----------

type worker struct {
	id         int64
	seed       uint64
	nodes      []*node
	order      []int
	rounds     int64
	next       int64
	shapeCalls int64
}

func mix64(x uint64) uint64 {
	x += 0x9E3779B97F4A7C15
	x = (x ^ (x >> 30)) * 0xBF58476D1CE4E5B9
	x = (x ^ (x >> 27)) * 0x94D049BB133111EB
	return x ^ (x >> 31)
}

func (w *worker) buildRound(r int64) {
	base := w.id*1_000_000_000 + r*1_000 + 1
	if cap(w.nodes) < nodeCount {
		w.nodes = make([]*node, nodeCount)
	}
	w.nodes = w.nodes[:nodeCount]
	for i := 0; i < nodeCount; i++ {
		id := base + int64(i)
		w.nodes[i] = &node{id: id, v: nodeMagic(id), tag: "a02"}
	}
}

func (w *worker) shuffle(r int64) {
	for i := range w.order {
		w.order[i] = i
	}
	x := mix64(w.seed ^ uint64(r)*0x9E3779B97F4A7C15)
	for i := len(w.order) - 1; i > 0; i-- {
		x = mix64(x + uint64(i))
		j := int(x % uint64(i+1))
		w.order[i], w.order[j] = w.order[j], w.order[i]
	}
}

func (w *worker) round(r int64) {
	w.buildRound(r)
	w.shuffle(r)
	for idx, si := range w.order {
		// 脏栈铺垫：每 shape 前按 seed 抖动深度递归（0..2*dirtyMax），改帧布局。
		depth := int(mix64(w.seed^uint64(r*131+int64(idx))) % uint64(dirtyMax*2))
		dirtyStack(w.seed, r, depth, w)
		sh := shapes[si]
		got, want := sh.run(w, r)
		if got != want {
			failf("phase=round shape=%s worker=%d round=%d seed=%d goarch=%s gomaxprocs=%d: checksum=%d want=%d",
				sh.name, w.id, r, w.seed, runtime.GOARCH, runtime.GOMAXPROCS(0), got, want)
		}
		w.shapeCalls++
		atomic.AddInt64(&beats, 1)
	}
	w.rounds++
}

func (w *worker) run(seconds int, deadline time.Time, fixed int64) {
	atomic.AddInt64(&started, 1)
	defer atomic.AddInt64(&finished, 1)
	w.order = make([]int, len(shapes))
	r := int64(0)
	for {
		if seconds > 0 {
			if !time.Now().Before(deadline) {
				break
			}
		} else if r >= fixed {
			break
		}
		w.round(r)
		w.next = r + 1
		r++
	}
}

func gcChurn(stop <-chan struct{}, wg *sync.WaitGroup) {
	defer wg.Done()
	var sink [][]byte
	for {
		select {
		case <-stop:
			return
		default:
		}
		for i := 0; i < 4; i++ {
			b := make([]byte, 1024)
			b[0] = byte(i)
			sink = append(sink[:0], b)
		}
		for i := range sink {
			sink[i] = nil
		}
		sink = sink[:0]
		runtime.GC()
		atomic.AddInt64(&gcCycles, 1)
		// window（GOMAXPROCS=1+STW）下无休眠 GC 循环会饿死 worker/watchdog。
		if runtime.GOMAXPROCS(0) == 1 {
			runtime.Gosched()
			time.Sleep(time.Millisecond)
		}
	}
}

func watchdog(interval time.Duration, stop <-chan struct{}, wg *sync.WaitGroup) {
	defer wg.Done()
	last := atomic.LoadInt64(&beats)
	lastChange := time.Now()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			cur := atomic.LoadInt64(&beats)
			if cur != last {
				last = cur
				lastChange = time.Now()
				continue
			}
			if time.Since(lastChange) > 6*interval {
				failf("phase=watchdog seed=%d goarch=%s gomaxprocs=%d: no worker progress for %s (beats=%d)",
					gSeed, runtime.GOARCH, runtime.GOMAXPROCS(0), time.Since(lastChange), cur)
			}
		}
	}
}

func waitGoroutines(base int, grace time.Duration) int {
	giveUp := time.Now().Add(grace)
	for {
		n := runtime.NumGoroutine()
		if n <= base || time.Now().After(giveUp) {
			return n
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func main() {
	setupCrashOutput()
	seconds := envInt("STRESS_SECONDS", 60, 0, 86400)
	workers := envInt("STRESS_WORKERS", 4, 1, 32)
	hb := envInt("STRESS_HEARTBEAT", 5, 1, 60)
	seed := envSeed(1)
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", 32, 1, 1000000))
	gSeed = seed

	fpRegs := fpArgRegs()
	intRegs := intArgRegs()
	if len(f64Patterns) < 16 || len(f32Patterns) < 16 {
		failf("phase=preflight seed=%d: pattern tables degenerated", seed)
	}

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds fp_arg_regs=%d int_arg_regs=%d shapes=%d nodes_per_round=%d dirty_max=%d f64_patterns=%d f32_patterns=%d conv_cases=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed,
		seconds, workers, fixed, hb, fpRegs, intRegs, len(shapes), nodeCount, dirtyMax,
		len(f64Patterns), len(f32Patterns), len(convTable))

	baseGoroutines := runtime.NumGoroutine()
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	ws := make([]*worker, workers)
	for i := 0; i < workers; i++ {
		ws[i] = &worker{id: int64(i), seed: seed*1_000_003 + uint64(i+1)*7919}
	}

	stop := make(chan struct{})
	var aux sync.WaitGroup
	aux.Add(1)
	go gcChurn(stop, &aux)
	aux.Add(1)
	go watchdog(time.Duration(hb)*time.Second, stop, &aux)

	var wg sync.WaitGroup
	for _, w := range ws {
		wg.Add(1)
		go func(w *worker) {
			defer wg.Done()
			w.run(seconds, deadline, fixed)
		}(w)
	}
	wg.Wait()
	close(stop)
	aux.Wait()

	if s, f := atomic.LoadInt64(&started), atomic.LoadInt64(&finished); s != int64(workers) || f != s {
		failf("phase=final seed=%d: started=%d finished=%d workers=%d", seed, s, f, workers)
	}

	var roundsTotal, callsTotal int64
	for _, w := range ws {
		roundsTotal += w.rounds
		callsTotal += w.shapeCalls
		if w.shapeCalls != w.rounds*int64(len(shapes)) {
			failf("phase=final seed=%d worker=%d: shape_calls=%d want=%d", seed, w.id, w.shapeCalls, w.rounds*int64(len(shapes)))
		}
		if seconds == 0 && w.next != fixed {
			failf("phase=final seed=%d worker=%d: rounds=%d want=%d", seed, w.id, w.next, fixed)
		}
	}
	if roundsTotal == 0 {
		failf("phase=final seed=%d: no rounds completed", seed)
	}

	ng := waitGoroutines(baseGoroutines, 5*time.Second)
	if ng > baseGoroutines+4 {
		failf("phase=final seed=%d: goroutines baseline=%d after=%d: goroutine leak", seed, baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d shape_calls=%d shapes=%d fp_arg_regs=%d int_arg_regs=%d gc_churn=%d num_gc=%d heap_alloc=%d heap_objects=%d goroutines=%d gomaxprocs=%d\n",
		roundsTotal, callsTotal, len(shapes), fpRegs, intRegs,
		atomic.LoadInt64(&gcCycles), m.NumGC, m.HeapAlloc, m.HeapObjects, ng, runtime.GOMAXPROCS(0))
	fmt.Printf("STRESS PASS %s\n", scenario)
}
