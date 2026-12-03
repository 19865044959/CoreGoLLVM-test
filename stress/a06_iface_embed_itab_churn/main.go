// A06: 接口嵌入/itab 矩阵（P0，covers L06/L17）。
// 审计缺口（audit_frontend_types.md §2）：接口嵌入零覆盖、itab 缓存 churn 零覆盖、
// 接口↔接口转换矩阵 ✗、接口作 map key ✗。本场景四个形态：
//   - formEmbed：多层接口嵌入提升 I1{A,B} ⊂ I2{I1,C} ⊂ I3{I2,D} + struct 三层嵌入
//     （E1 ⊂ E2 ⊂ S3，含提升字段访问）经 I3 调用 A/B/C/D（提升链）；值/指针两种装箱；
//     接口↔接口转换矩阵（具体→I1→I2→I3 往返、断言 ok/失败、空接口往返、type switch
//     混合）；歧义校验（Ambig{AX,BY} 同名方法 M、Diam{S3,E2} 菱形——类型不满足接口，
//     但唯一提升方法仍可直调）；嵌入字段地址逃逸。
//   - formZoo：24 个不同具体类型（vh1/vh2 值接收者 + ph1/ph2 指针接收者 + 泛型实例
//     vg[T]/pg[T] 各 10 实例化）同时满足 Counter 接口；每轮循环装箱（快路径 itab）
//   - 断言回自身具体类型 + 错型断言 + 接口方法派发（Sum/Kind 独立 canary）
//   - 空接口慢路径断言 + 每 7 类型一次 GC（itab 缓存查找/替换压力）。
//   - formIfaceMap：map[any]int64 多具体 key（*node/string/int/[2]int64/struct/bool）
//     插入→GC→逐键验证→删除重插→缺席验证（接口 hash/eq 生成 + GC）。
//   - formBig：约 400B 大结构（24 指针 + 24 word + acc 指针）值/指针装箱 + 断言 +
//     跨 GC 分字段校验。
//
// 每轮全部形态 + 独立 GC churn；校验方法派发结果 == 期望（每类型独立 canary），
// 断言正确性（ok/失败），崩溃即命中。
//
// 官方 Go 恒 PASS；崩溃 = 编译器 bug（itab/嵌入提升/方法集错）；FAIL = 静默调错方法或 UAF。
package main

import (
	"fmt"
	"os"
	"reflect"
	"runtime"
	"runtime/debug"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const (
	scenario = "a06_iface_embed_itab_churn"

	zooVgT     = 10           // vg[T]/pg[T] 实例化数
	zooN       = 4 + 2*zooVgT // 4 手写 + 20 泛型实例 = 24 个具体类型
	gcEveryZoo = 7            // zoo 每 7 类型注入一次 GC
)

// ---------------------------------------------------------------- 基础 canary

type node struct {
	id int64
	v  int64
}

func nodeMagic(seed uint64, id int64) int64 {
	x := seed + uint64(id)*0x9E3779B97F4A7C15
	x ^= x >> 33
	x *= 0xff51afd7ed558ccd
	x ^= x >> 33
	x *= 0xc4ceb9fe1a85ec53
	x ^= x >> 33
	if x == 0 {
		x = 0x5DEECE66D
	}
	return int64(x)
}

func newNode(seed uint64, id int64) *node {
	return &node{id: id, v: nodeMagic(seed, id)}
}

//go:noinline
func checkNode(n *node, seed uint64, wantID int64, phase string) {
	if n == nil {
		failf("phase=%s: nil *node want id=%d (UAF/漏标)", phase, wantID)
	}
	if n.id != wantID || n.v != nodeMagic(seed, n.id) {
		failf("phase=%s: canary mismatch id=%d want=%d v=%#x want=%#x (UAF/复用)",
			phase, n.id, wantID, n.v, nodeMagic(seed, wantID))
	}
	atomic.AddInt64(&gChecks, 1)
	runtime.KeepAlive(n)
}

// ---------------------------------------------------------------- 接口嵌入提升链

type I1 interface {
	A() int64
	B() int64
}

type I2 interface {
	I1
	C() int64
}

type I3 interface {
	I2
	D() int64
}

type E1 struct{ v int64 }

func (e E1) A() int64 { return e.v + 1 }
func (e E1) B() int64 { return e.v + 2 }

type E2 struct{ E1 }

func (e E2) C() int64 { return e.v + 3 } // e.v 经嵌入提升

type S3 struct{ E2 }

func (s S3) D() int64 { return s.v + 4 } // s.v 经两层嵌入提升

// 编译期正向校验：嵌入提升满足各层接口。
var (
	_ I1 = E1{}
	_ I1 = (*E1)(nil)
	_ I2 = E2{}
	_ I2 = (*E2)(nil)
	_ I3 = S3{}
	_ I3 = (*S3)(nil)
)

// 歧义组：两个嵌入在**相同深度**提供同名方法 → 方法不提升 → 类型不满足接口
// （Go 规范：深度 = 沿嵌入链到方法声明的层数；只在最浅深度唯一时才是合法选择器）。
type AX struct{ v int64 }

func (AX) M() int64 { return 111 }

type BY struct{ v int64 }

func (BY) M() int64 { return 222 }

type Ambig struct {
	AX
	BY
}

type MOnly interface{ M() int64 }

// PA：A 的同签名独立实现（用于构造同深度歧义）。
type PA struct{ v int64 }

func (PA) A() int64 { return 1001 }

// AmbD3：A/B/C 全部同深度歧义（两个 {E2} 同深嵌入）。
type D3 struct{ E2 }

type AmbD3 struct {
	D3
	D3b
}

type D3b struct{ E2 }

// AmbigI1：A 歧义、B 唯一——不满足 I1，但 B 仍可直调。
type P1 struct{ E1 }

type P2 struct{ PA }

type AmbigI1 struct {
	P1
	P2
}

// DiamPos：合法菱形——A/B/C 经更浅的 E2 路径唯一提升，D 经 S3（最浅深度者胜）。
type DiamPos struct {
	S3
	E2
}

var _ I3 = DiamPos{} // 编译期正向：浅深度路径使菱形仍然满足 I3

// ---------------------------------------------------------------- Counter 动物园

type Counter interface {
	Bump(n int64)
	Sum() int64
	Kind() string
}

// vh1/vh2：手写值接收者（装箱拷贝，状态经 acc 指针共享）。
type vh1 struct {
	acc  *int64
	base int64
	tag  string
	pad  [8]uint64
}

func (v vh1) Bump(n int64) { atomic.AddInt64(v.acc, n) }
func (v vh1) Sum() int64   { return atomic.LoadInt64(v.acc) + v.base }
func (v vh1) Kind() string { return v.tag }

type vh2 struct {
	acc  *int64
	base int64
	tag  string
	xs   [3]*node
}

func (v vh2) Bump(n int64) { atomic.AddInt64(v.acc, n) }
func (v vh2) Sum() int64   { return atomic.LoadInt64(v.acc) + v.base }
func (v vh2) Kind() string { return v.tag }

// ph1/ph2：手写指针接收者。
type ph1 struct {
	acc  *int64
	base int64
	tag  string
	pad  [12]uint64
}

func (p *ph1) Bump(n int64) { atomic.AddInt64(p.acc, n) }
func (p *ph1) Sum() int64   { return atomic.LoadInt64(p.acc) + p.base }
func (p *ph1) Kind() string { return p.tag }

type ph2 struct {
	acc  *int64
	base int64
	tag  string
	xs   [5]*node
}

func (p *ph2) Bump(n int64) { atomic.AddInt64(p.acc, n) }
func (p *ph2) Sum() int64   { return atomic.LoadInt64(p.acc) + p.base }
func (p *ph2) Kind() string { return p.tag }

// vg[T]/pg[T]：泛型实例（每个 T 实例化是一个独立具体类型 + 独立 itab）。
type vg[T any] struct {
	acc  *int64
	base int64
	tag  string
	pad  T
}

func (v vg[T]) Bump(n int64) { atomic.AddInt64(v.acc, n) }
func (v vg[T]) Sum() int64   { return atomic.LoadInt64(v.acc) + v.base }
func (v vg[T]) Kind() string { return v.tag }

type pg[T any] struct {
	acc  *int64
	base int64
	tag  string
	pad  T
}

func (p *pg[T]) Bump(n int64) { atomic.AddInt64(p.acc, n) }
func (p *pg[T]) Sum() int64   { return atomic.LoadInt64(p.acc) + p.base }
func (p *pg[T]) Kind() string { return p.tag }

//go:noinline
func selfVg[T any](c Counter) (bool, int64) {
	x, ok := c.(vg[T])
	if !ok {
		return false, 0
	}
	return true, x.Sum()
}

//go:noinline
func selfPg[T any](c Counter) (bool, int64) {
	x, ok := c.(*pg[T])
	if !ok {
		return false, 0
	}
	return true, x.Sum()
}

// zi：动物园条目——iface 装箱实例 + 自身具体类型断言 + 错型断言（必须失败）。
type zi struct {
	iface Counter
	tag   string
	base  int64
	self  func(Counter) (bool, int64) // 快路径：断言回自身具体类型
	bad   func(Counter) bool          // 错型断言：必须返回 false
}

func mkVgZoo(seed uint64, wk int64) []zi {
	out := []zi{
		{vh1{acc: new(int64), base: 100, tag: "vh1", pad: [8]uint64{1}}, "vh1", 100,
			func(c Counter) (bool, int64) {
				if x, ok := c.(vh1); ok {
					return true, x.Sum()
				}
				return false, 0
			},
			func(c Counter) bool { _, ok := c.(*ph1); return ok }},
		{vh2{acc: new(int64), base: 200, tag: "vh2"}, "vh2", 200,
			func(c Counter) (bool, int64) {
				if x, ok := c.(vh2); ok {
					return true, x.Sum()
				}
				return false, 0
			},
			func(c Counter) bool { _, ok := c.(vg[node]); return ok }},
		{&ph1{acc: new(int64), base: 300, tag: "ph1"}, "ph1", 300,
			func(c Counter) (bool, int64) {
				if x, ok := c.(*ph1); ok {
					return true, x.Sum()
				}
				return false, 0
			},
			func(c Counter) bool { _, ok := c.(vh1); return ok }},
		{&ph2{acc: new(int64), base: 400, tag: "ph2"}, "ph2", 400,
			func(c Counter) (bool, int64) {
				if x, ok := c.(*ph2); ok {
					return true, x.Sum()
				}
				return false, 0
			},
			func(c Counter) bool { _, ok := c.(*pg[string]); return ok }},
	}
	// vg[T] × 10 实例化（值接收者）
	out = append(out,
		mkVg[node](seed, wk, "vg.node", 1000),
		mkVg[string](seed, wk, "vg.string", 1100),
		mkVg[[4]int64](seed, wk, "vg.[4]int64", 1200),
		mkVg[[8]int64](seed, wk, "vg.[8]int64", 1300),
		mkVg[rec6](seed, wk, "vg.rec6", 1400),
		mkVg[[2]*node](seed, wk, "vg.[2]*node", 1500),
		mkVg[uint64](seed, wk, "vg.uint64", 1600),
		mkVg[byte](seed, wk, "vg.byte", 1700),
		mkVg[bool](seed, wk, "vg.bool", 1800),
		mkVg[int32](seed, wk, "vg.int32", 1900),
	)
	// pg[T] × 10 实例化（指针接收者）
	out = append(out,
		mkPg[node](seed, wk, "pg.node", 2000),
		mkPg[string](seed, wk, "pg.string", 2100),
		mkPg[[4]int64](seed, wk, "pg.[4]int64", 2200),
		mkPg[[8]int64](seed, wk, "pg.[8]int64", 2300),
		mkPg[rec6](seed, wk, "pg.rec6", 2400),
		mkPg[[2]*node](seed, wk, "pg.[2]*node", 2500),
		mkPg[uint64](seed, wk, "pg.uint64", 2600),
		mkPg[byte](seed, wk, "pg.byte", 2700),
		mkPg[bool](seed, wk, "pg.bool", 2800),
		mkPg[int32](seed, wk, "pg.int32", 2900),
	)
	return out
}

// rec6：泛型实例化的 pad 用结构（含指针）。
type rec6 struct {
	id  int64
	ps  [2]*node
	seq int64
}

func mkVg[T any](seed uint64, wk int64, tag string, base int64) zi {
	v := vg[T]{acc: new(int64), base: base, tag: tag}
	return zi{iface: v, tag: tag, base: base,
		self: func(c Counter) (bool, int64) { return selfVg[T](c) },
		bad:  func(c Counter) bool { _, ok := c.(*pg[T]); return ok }, // 值/指针 itab 错型断言必须失败
	}
}

func mkPg[T any](seed uint64, wk int64, tag string, base int64) zi {
	p := pg[T]{acc: new(int64), base: base, tag: tag}
	return zi{iface: &p, tag: tag, base: base,
		self: func(c Counter) (bool, int64) { return selfPg[T](c) },
		bad:  func(c Counter) bool { _, ok := c.(vg[T]); return ok }, // 指针/值 itab 错型断言必须失败
	}
}

// ---------------------------------------------------------------- 全局状态

type formKind int64

const (
	formEmbed formKind = iota
	formZoo
	formIfaceMap
	formBig
	formCount
)

var formNames = [int(formCount)]string{"embed_promote", "itab_zoo", "iface_map_key", "big_iface"}

var (
	gSeed    uint64
	gBeats   int64
	gChecks  int64
	gGates   int64
	gGcChurn int64
	gStarted int64
	gFinish  int64
	gForms   [int(formCount)]int64
)

func failf(format string, args ...interface{}) {
	fmt.Printf("FAIL: seed=%d "+format+"\n", append([]interface{}{gSeed}, args...)...)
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

//go:noinline
func gcGate() {
	runtime.GC()
	atomic.AddInt64(&gGates, 1)
}

func gcChurn(stop <-chan struct{}, wg *sync.WaitGroup) {
	defer wg.Done()
	oneP := runtime.GOMAXPROCS(0) == 1
	for {
		select {
		case <-stop:
			return
		default:
		}
		runtime.GC()
		atomic.AddInt64(&gGcChurn, 1)
		runtime.Gosched()
		if oneP {
			time.Sleep(time.Millisecond)
		}
	}
}

func watchdog(interval time.Duration, stop <-chan struct{}, wg *sync.WaitGroup) {
	defer wg.Done()
	last := atomic.LoadInt64(&gBeats)
	lastChange := time.Now()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			cur := atomic.LoadInt64(&gBeats)
			if cur != last {
				last = cur
				lastChange = time.Now()
				continue
			}
			if time.Since(lastChange) > 6*interval {
				failf("phase=watchdog: 6 个心跳周期无进展 (%s, beats=%d)", time.Since(lastChange), cur)
			}
		}
	}
}

func waitBaseline(base, need int, grace time.Duration) int {
	giveUp := time.Now().Add(grace)
	stable := 0
	for {
		n := runtime.NumGoroutine()
		if n <= base+4 {
			stable++
			if stable >= need {
				return n
			}
		} else {
			stable = 0
		}
		if time.Now().After(giveUp) {
			return runtime.NumGoroutine()
		}
		time.Sleep(10 * time.Millisecond)
	}
}

//go:noinline
func checkI3(i I3, want int64, phase string) {
	a, b, c, d := i.A(), i.B(), i.C(), i.D()
	if a != want+1 || b != want+2 || c != want+3 || d != want+4 {
		failf("phase=%s: I3 提升链派发错 A=%d B=%d C=%d D=%d want base=%d",
			phase, a, b, c, d, want)
	}
	atomic.AddInt64(&gChecks, 1)
}

// typeSwitchProbe：接口 type switch 混合（I3/I2/I1/Counter/default）。
//
//go:noinline
func typeSwitchProbe(v any) string {
	switch t := v.(type) {
	case I3:
		_ = t.D()
		return "I3"
	case I2:
		_ = t.C()
		return "I2"
	case I1:
		_ = t.A()
		return "I1"
	case Counter:
		_ = t.Sum()
		return "Counter"
	default:
		return "default"
	}
}

// ---------------------------------------------------------------- formEmbed

//go:noinline
func embedRound(seed uint64, base int64, r int64) int64 {
	// 指针装箱 + 三层嵌入提升链直调
	s := &S3{E2: E2{E1: E1{v: base}}}
	gcGate()
	if s.A() != base+1 || s.B() != base+2 || s.C() != base+3 || s.D() != base+4 {
		failf("phase=a06.embed seed=%d base=%d: 提升链直调错 A=%d B=%d C=%d D=%d",
			seed, base, s.A(), s.B(), s.C(), s.D())
	}
	// 经 I3 派发（指针 itab）
	var i3 I3 = s
	gcGate()
	checkI3(i3, base, "a06.embed.ptr")

	// 值装箱（值 itab）
	sv := S3{E2: E2{E1: E1{v: base + 10}}}
	var i3v I3 = sv
	gcGate()
	checkI3(i3v, base+10, "a06.embed.val")

	// 接口↔接口转换矩阵：具体→I1→I2→I3 往返
	i2, ok2 := i3.(I2)
	if !ok2 {
		failf("phase=a06.embed seed=%d base=%d: I3→I2 断言应 ok", seed, base)
	}
	i1, ok1 := i2.(I1)
	if !ok1 {
		failf("phase=a06.embed seed=%d base=%d: I2→I1 断言应 ok", seed, base)
	}
	gcGate()
	back3, ok3 := i1.(I3)
	if !ok3 {
		failf("phase=a06.embed seed=%d base=%d: I1→I3 断言应 ok", seed, base)
	}
	checkI3(back3, base, "a06.embed.roundtrip")
	if i2.A() != base+1 || i2.C() != base+3 {
		failf("phase=a06.embed seed=%d base=%d: 中间接口层派发错", seed, base)
	}
	if i1.B() != base+2 {
		failf("phase=a06.embed seed=%d base=%d: I1 层派发错", seed, base)
	}

	// 失败路径：E1 只满足 I1
	var j1 I1 = &E1{v: base + 20}
	gcGate()
	if j1.A() != base+21 || j1.B() != base+22 {
		failf("phase=a06.embed seed=%d base=%d: E1 I1 派发错", seed, base)
	}
	if _, ok := j1.(I2); ok {
		failf("phase=a06.embed seed=%d base=%d: E1→I2 断言应失败", seed, base)
	}
	if _, ok := j1.(I3); ok {
		failf("phase=a06.embed seed=%d base=%d: E1→I3 断言应失败", seed, base)
	}
	if _, ok := any(j1).(I3); ok {
		failf("phase=a06.embed seed=%d base=%d: 空接口→I3 断言应失败", seed, base)
	}

	// 空接口往返（非空→空→非空）
	var e any = i3
	gcGate()
	if b, ok := e.(I3); !ok {
		failf("phase=a06.embed seed=%d base=%d: 空接口→I3 断言应 ok", seed, base)
	} else {
		checkI3(b, base, "a06.embed.any-roundtrip")
	}

	// type switch 混合
	swVals := []any{
		&S3{E2: E2{E1: E1{v: base + 30}}},
		E1{v: base + 31},
		Ambig{},
		AX{},
		"a06str",
		mkVg[node](seed, 0, "sw", 9999).iface,
	}
	swWant := []string{"I3", "I1", "default", "default", "default", "Counter"}
	for k, v := range swVals {
		if got := typeSwitchProbe(v); got != swWant[k] {
			failf("phase=a06.embed seed=%d base=%d: type switch[%d]=%s want=%s", seed, base, k, got, swWant[k])
		}
	}

	// 歧义：Ambig 不满足 MOnly；AX/BY 各自满足
	gcGate()
	if _, ok := any(Ambig{}).(MOnly); ok {
		failf("phase=a06.embed seed=%d base=%d: Ambig 应不满足 MOnly（同名方法歧义）", seed, base)
	}
	if x, ok := any(AX{}).(MOnly); !ok || x.M() != 111 {
		failf("phase=a06.embed seed=%d base=%d: AX 应满足 MOnly", seed, base)
	}
	if x, ok := any(BY{}).(MOnly); !ok || x.M() != 222 {
		failf("phase=a06.embed seed=%d base=%d: BY 应满足 MOnly", seed, base)
	}
	// 全层歧义：AmbD3 不满足 I1/I2/I3
	if _, ok := any(AmbD3{D3: D3{E2: E2{E1: E1{v: base + 40}}}, D3b: D3b{E2: E2{E1: E1{v: base + 41}}}}).(I1); ok {
		failf("phase=a06.embed seed=%d base=%d: AmbD3 应不满足 I1（同深度 A/B/C 歧义）", seed, base)
	}
	if _, ok := any(AmbD3{}).(I2); ok {
		failf("phase=a06.embed seed=%d base=%d: AmbD3 应不满足 I2", seed, base)
	}
	if _, ok := any(AmbD3{}).(I3); ok {
		failf("phase=a06.embed seed=%d base=%d: AmbD3 应不满足 I3", seed, base)
	}
	// 部分歧义：AmbigI1 不满足 I1（A 歧义），但唯一提升方法 B 仍可直调
	if _, ok := any(AmbigI1{P1: P1{E1: E1{v: base + 45}}, P2: P2{PA: PA{v: base + 46}}}).(I1); ok {
		failf("phase=a06.embed seed=%d base=%d: AmbigI1 应不满足 I1（A 歧义）", seed, base)
	}
	b := AmbigI1{P1: P1{E1: E1{v: base + 45}}, P2: P2{PA: PA{v: base + 46}}}
	if b.B() != base+47 {
		failf("phase=a06.embed seed=%d base=%d: AmbigI1 唯一提升方法 B=%d want=%d", seed, base, b.B(), base+47)
	}
	// 合法菱形：浅深度路径唯一（A/B/C 经 E2，D 经 S3）→ 满足 I3
	gcGate()
	dp, okDp := any(DiamPos{S3: S3{E2: E2{E1: E1{v: base + 48}}}, E2: E2{E1: E1{v: base + 48}}}).(I3)
	if !okDp {
		failf("phase=a06.embed seed=%d base=%d: DiamPos 应满足 I3（浅深度者胜）", seed, base)
	} else {
		checkI3(dp, base+48, "a06.embed.diamond")
	}

	// 嵌入字段地址逃逸 + GC
	addr := &s.E1.v
	gcGate()
	if *addr != base {
		failf("phase=a06.embed seed=%d base=%d: 嵌入字段地址内容=%d want=%d", seed, base, *addr, base)
	}
	atomic.AddInt64(&gForms[formEmbed], 1)
	return 1
}

// ---------------------------------------------------------------- formZoo

//go:noinline
func zooRound(w *worker, r int64) int64 {
	w.bumps++
	n := int64(0)
	for k := range w.zoo {
		z := &w.zoo[k]
		z.iface.Bump(1) // 经接口派发（itab 调用）
		// 快路径：断言回自身具体类型
		ok, sum := z.self(z.iface)
		if !ok {
			failf("phase=a06.zoo seed=%d r=%d tag=%s: 断言回自身类型失败（快路径 itab 错）", w.seed, r, z.tag)
		}
		if sum != z.base+w.bumps {
			failf("phase=a06.zoo seed=%d r=%d tag=%s: Sum=%d want=%d（派发错/状态损坏）", w.seed, r, z.tag, sum, z.base+w.bumps)
		}
		// 错型断言必须失败
		if z.bad(z.iface) {
			failf("phase=a06.zoo seed=%d r=%d tag=%s: 错型断言意外成功（itab 串扰）", w.seed, r, z.tag)
		}
		// 接口方法派发校验（Kind 独立 canary）
		if kind := z.iface.Kind(); kind != z.tag {
			failf("phase=a06.zoo seed=%d r=%d tag=%s: Kind=%s（方法派发到错误实现）", w.seed, r, z.tag, kind)
		}
		// 空接口慢路径断言
		var e any = z.iface
		back, ok2 := e.(Counter)
		if !ok2 {
			failf("phase=a06.zoo seed=%d r=%d tag=%s: 慢路径断言失败", w.seed, r, z.tag)
		}
		if back.Sum() != z.base+w.bumps {
			failf("phase=a06.zoo seed=%d r=%d tag=%s: 慢路径 Sum=%d want=%d", w.seed, r, z.tag, back.Sum(), z.base+w.bumps)
		}
		if k%gcEveryZoo == gcEveryZoo-1 {
			gcGate() // itab 缓存跨 GC（查找/替换压力）
		}
		n++
	}
	gcGate()
	// 全部实例再经接口快速重扫一遍（跨 GC 后 itab 缓存一致性）
	for k := range w.zoo {
		z := &w.zoo[k]
		if z.iface.Sum() != z.base+w.bumps {
			failf("phase=a06.zoo seed=%d r=%d tag=%s: GC 后 Sum=%d want=%d", w.seed, r, z.tag, z.iface.Sum(), z.base+w.bumps)
		}
	}
	atomic.AddInt64(&gForms[formZoo], n)
	return n
}

// ---------------------------------------------------------------- formIfaceMap

type keyStruct struct{ k1, k2 int64 }

//go:noinline
func ifaceMapRound(w *worker, seed uint64, base int64, r int64) int64 {
	m := w.im
	// 每轮新增 2 个新键（node 指针 + struct），值带轮次戳
	pn := newNode(seed, base+50)
	ks := keyStruct{k1: base + 51, k2: r}
	m[pn] = base + 100
	m[ks] = base + 101
	// 固定键组（指针/string/int/数组/bool）
	keys := []any{
		pn,
		ks,
		"a06k1",
		"a06k2",
		int64(42),
		int64(43),
		[2]int64{1, 2},
		keyStruct{3, 4},
		true,
		false,
	}
	vals := []int64{base + 100, base + 101, 7, 8, 9, 10, 11, 12, 13, 14}
	for i := range keys {
		m[keys[i]] = vals[i]
	}
	gcGate() // 接口键跨 GC（hash/eq 函数 + 键对象存活）
	for i := range keys {
		if got, ok := m[keys[i]]; !ok || got != vals[i] {
			failf("phase=a06.imap seed=%d base=%d r=%d: key[%d]=(%v) got=%d ok=%v want=%d",
				seed, base, r, i, keys[i], got, ok, vals[i])
		}
	}
	// 缺席查询（nil key 与陌生 key）
	if _, ok := m[any("a06absent")]; ok {
		failf("phase=a06.imap seed=%d base=%d r=%d: 陌生 key 意外命中", seed, base, r)
	}
	if _, ok := m[any((*node)(nil))]; ok {
		failf("phase=a06.imap seed=%d base=%d r=%d: nil 指针 key 意外命中", seed, base, r)
	}
	// 删除 + 重插
	delete(m, "a06k1")
	delete(m, keyStruct{3, 4})
	gcGate()
	if _, ok := m["a06k1"]; ok {
		failf("phase=a06.imap seed=%d base=%d r=%d: 已删除 key 仍在", seed, base, r)
	}
	if _, ok := m[keyStruct{3, 4}]; ok {
		failf("phase=a06.imap seed=%d base=%d r=%d: 已删除 struct key 仍在", seed, base, r)
	}
	m["a06k1"] = 107
	m[keyStruct{3, 4}] = 112
	gcGate()
	if got := m["a06k1"]; got != 107 {
		failf("phase=a06.imap seed=%d base=%d r=%d: 重插值=%d want=107", seed, base, r, got)
	}
	if got := m[keyStruct{3, 4}]; got != 112 {
		failf("phase=a06.imap seed=%d base=%d r=%d: 重插 struct 值=%d want=112", seed, base, r, got)
	}
	// 清理本轮的 node/struct 键（下轮重插新键，控制 map 大小）
	delete(m, pn)
	delete(m, ks)
	atomic.AddInt64(&gForms[formIfaceMap], 1)
	return 1
}

// ---------------------------------------------------------------- formBig

// bigVal：约 400B 大结构（24 指针 + 24 word + acc 指针）。
type bigVal struct {
	acc  *int64
	id   int64
	tag  string
	ptrs [24]*node
	data [24]uint64
}

func (b bigVal) Bump(n int64) { atomic.AddInt64(b.acc, n) }
func (b bigVal) Sum() int64   { return atomic.LoadInt64(b.acc) + b.id }
func (b bigVal) Kind() string { return b.tag }

func fillBig(seed uint64, id int64) bigVal {
	b := bigVal{acc: new(int64), id: id, tag: "big"}
	for i := range b.ptrs {
		b.ptrs[i] = newNode(seed, id+1000+int64(i))
	}
	for i := range b.data {
		b.data[i] = uint64(id)*0x9E37 + uint64(i) + 1
	}
	return b
}

//go:noinline
func checkBig(b bigVal, seed uint64, id int64, phase string) {
	if b.id != id || b.tag != "big" {
		failf("phase=%s: big id=%d tag=%s want id=%d", phase, b.id, b.tag, id)
	}
	for i := range b.ptrs {
		checkNode(b.ptrs[i], seed, id+1000+int64(i), phase+".ptrs")
	}
	if b.data[0] != uint64(id)*0x9E37+1 || b.data[23] != uint64(id)*0x9E37+24 {
		failf("phase=%s: big data 哨兵损坏", phase)
	}
	atomic.AddInt64(&gChecks, 1)
}

//go:noinline
func bigRound(seed uint64, base int64) int64 {
	bv := fillBig(seed, base+60)
	gcGate()
	var c Counter = bv // 值装箱（拷贝 ~400B）
	gcGate()
	c.Bump(1)
	if c.Sum() != 1+base+60 || c.Kind() != "big" {
		failf("phase=a06.big seed=%d base=%d: 接口派发 Sum=%d Kind=%s", seed, base, c.Sum(), c.Kind())
	}
	// 断言回值类型（值 itab）
	back, ok := c.(bigVal)
	if !ok {
		failf("phase=a06.big seed=%d base=%d: 断言回 bigVal 失败", seed, base)
	}
	gcGate()
	checkBig(back, seed, base+60, "a06.big.val")
	// 指针装箱（指针 itab，经自动解引用满足接口）
	var cp Counter = &bv
	gcGate()
	cp.Bump(2)
	if cp.Sum() != 3+base+60 {
		failf("phase=a06.big seed=%d base=%d: 指针装箱 Sum=%d want=%d", seed, base, cp.Sum(), 3+base+60)
	}
	bp, ok2 := cp.(*bigVal)
	if !ok2 {
		failf("phase=a06.big seed=%d base=%d: 断言回 *bigVal 失败", seed, base)
	}
	checkBig(*bp, seed, base+60, "a06.big.ptr")
	// 慢路径：空接口→Counter
	var e any = c
	back2, ok3 := e.(Counter)
	if !ok3 {
		failf("phase=a06.big seed=%d base=%d: 慢路径断言失败", seed, base)
	}
	if back2.Kind() != "big" {
		failf("phase=a06.big seed=%d base=%d: 慢路径 Kind=%s", seed, base, back2.Kind())
	}
	atomic.AddInt64(&gForms[formBig], 1)
	return 1
}

// ---------------------------------------------------------------- worker

type worker struct {
	id     int64
	seed   uint64
	zoo    []zi
	bumps  int64
	im     map[any]int64
	rounds int64
}

func (w *worker) round(r int64) {
	base := int64(w.id)*1_000_000_000 + 1_000_000 + r*50_000
	embedRound(w.seed, base, r)
	zooRound(w, r)
	ifaceMapRound(w, w.seed, base, r)
	bigRound(w.seed, base)
	w.rounds++
	atomic.AddInt64(&gBeats, 1)
}

func (w *worker) run(seconds int, deadline time.Time, fixed int64) {
	atomic.AddInt64(&gStarted, 1)
	defer atomic.AddInt64(&gFinish, 1)
	r := int64(0)
	for {
		if seconds > 0 {
			if time.Now().After(deadline) {
				break
			}
		} else if r >= fixed {
			break
		}
		w.round(r)
		r++
	}
}

func main() {
	setupCrashOutput()
	seconds := envInt("STRESS_SECONDS", 60, 0, 86400)
	workers := envInt("STRESS_WORKERS", 4, 1, 16)
	hb := envInt("STRESS_HEARTBEAT", 5, 1, 60)
	seed := envSeed(1)
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", 30, 1, 1000000))
	gSeed = seed

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds zoo_types=%d gc_every_zoo=%d sizes(E1,E2,S3,bigVal,vg[node])=%d,%d,%d,%d,%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0),
		seed, seconds, workers, fixed, hb, zooN, gcEveryZoo,
		reflect.TypeOf(E1{}).Size(), reflect.TypeOf(E2{}).Size(), reflect.TypeOf(S3{}).Size(),
		reflect.TypeOf(bigVal{}).Size(), reflect.TypeOf(vg[node]{}).Size())
	fmt.Printf("scenario=%s phase=preflight note=iface_embed_itab; forms=%v\n", scenario, formNames[:])

	runtime.GC()
	baseGoroutines := runtime.NumGoroutine()

	stop := make(chan struct{})
	var aux sync.WaitGroup
	aux.Add(1)
	go gcChurn(stop, &aux)
	aux.Add(1)
	go watchdog(time.Duration(hb)*time.Second, stop, &aux)

	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	ws := make([]*worker, workers)
	for i := 0; i < workers; i++ {
		ws[i] = &worker{
			id:   int64(i),
			seed: seed*1_000_003 + uint64(i+1)*7919,
			zoo:  mkVgZoo(seed, int64(i)),
			im:   make(map[any]int64, 32),
		}
	}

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

	var rounds int64
	for _, w := range ws {
		rounds += w.rounds
		if seconds == 0 && w.rounds != fixed {
			failf("phase=final worker=%d: rounds=%d want=%d", w.id, w.rounds, fixed)
		}
	}
	if rounds == 0 {
		failf("phase=final: 没有完成任何轮次")
	}
	if s, f := atomic.LoadInt64(&gStarted), atomic.LoadInt64(&gFinish); s != int64(workers) || f != s {
		failf("phase=final: workers started=%d finished=%d want=%d", s, f, workers)
	}
	if atomic.LoadInt64(&gChecks) == 0 {
		failf("phase=final: 没有执行 canary 校验")
	}
	if got := atomic.LoadInt64(&gForms[formEmbed]); got != rounds {
		failf("phase=final: embed 轮数=%d want=%d", got, rounds)
	}
	if got := atomic.LoadInt64(&gForms[formZoo]); got != rounds*zooN {
		failf("phase=final: zoo 装箱/派发=%d want=%d", got, rounds*zooN)
	}
	if got := atomic.LoadInt64(&gForms[formIfaceMap]); got != rounds {
		failf("phase=final: iface-map 轮数=%d want=%d", got, rounds)
	}
	if got := atomic.LoadInt64(&gForms[formBig]); got != rounds {
		failf("phase=final: big 轮数=%d want=%d", got, rounds)
	}
	for _, w := range ws {
		if len(w.im) > 32 {
			failf("phase=final worker=%d: iface-map 泄漏 len=%d", w.id, len(w.im))
		}
	}

	runtime.GC()
	runtime.GC()
	ng := waitBaseline(baseGoroutines, 6, 5*time.Second)
	if ng > baseGoroutines+4 {
		failf("phase=final: goroutines baseline=%d after=%d: goroutine 泄漏", baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d canary_checks=%d gates=%d gc_churn=%d embed=%d zoo_dispatch=%d iface_map=%d big=%d num_gc=%d heap_alloc=%d heap_objects=%d goroutines_start=%d goroutines_final=%d\n",
		rounds, atomic.LoadInt64(&gChecks), atomic.LoadInt64(&gGates),
		atomic.LoadInt64(&gGcChurn),
		atomic.LoadInt64(&gForms[formEmbed]), atomic.LoadInt64(&gForms[formZoo]),
		atomic.LoadInt64(&gForms[formIfaceMap]), atomic.LoadInt64(&gForms[formBig]),
		m.NumGC, m.HeapAlloc, m.HeapObjects, baseGoroutines, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
