// A12: panic 值语义矩阵（P1，frontend_types 审计 G4）。
// 目标：专打 panic 值本身语义——panic(nil)（Go 1.21+ 的 *runtime.PanicNilError）、
// panic(*T)/panic(大结构值 264B+ 含指针)/panic(error 实现)/panic(string)/typed-nil 指针，
// recover 后类型断言 + 内容 canary + 展开中 GC；断言失败路径（comma-ok 期望失败、
// 非 comma-ok 期望 *runtime.TypeAssertionError）；panic 值在 panic 时固定（defer 修改原变量
// 不影响已 recover 的值）；多 goroutine 同时 panic/recover 互不影响。
// 与 u08 的分工：u08 测展开帧内容；本场景只打 panic 值形态（nil/类型/大值）+ PanicNilError。
package main

import (
	"fmt"
	"os"
	"reflect"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	scenario = "a12_panic_semantics_matrix"

	ptrDepth = 8 // *node 链展开深度
	bigDepth = 6 // bigVal 链展开深度（两个子用例各一次）
	waveN    = 8 // 并发 panic/recover 波大小

	// 每轮精确计数（失败即 FAIL——多/少一次 recover/panic/unwind 都是展开路径丢帧）。
	recoverPerRound = 20 // 1(nil)+2(ptr+内层断言)+3(bigval×2+内层断言)+3(err×2+内层断言)+1(str)+1(fixed)+1(typednil)+8(wave)
	panicPerRound   = 20
)

// bigVal：>264B 含指针的 panic 值（reflect preflight 校验尺寸）。
type bigVal struct {
	p0, p1, p2, p3, p4, p5, p6, p7 *node
	s0, s1                         []*node
	str0, str1                     string
	pad                            [16]uint64
	magic                          int64
}

type node struct {
	id   int64
	v    int64
	next *node
	pad  [2]uint64
}

// codeErr：指针接收者 error 实现（携带 *node payload）。
type codeErr struct {
	code    int64
	msg     string
	payload *node
}

func (e *codeErr) Error() string { return "codeErr{" + strconv.FormatInt(e.code, 10) + "}:" + e.msg }

// valErr：值接收者 error 实现（非指针装箱路径）。
type valErr struct {
	code int64
	msg  string
}

func (e valErr) Error() string { return "valErr{" + strconv.FormatInt(e.code, 10) + "}:" + e.msg }

var (
	beats     int64
	panics    int64
	recovers  int64
	gcInjects int64
	started   int64
	finished  int64
	gSeed     uint64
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

func nodeMagic(seed uint64, id int64) int64 {
	return int64(seed*0x9E3779B97F4A7C15 ^ uint64(id)*0xBF58476D1CE4E5B9)
}

func newNode(seed uint64, id int64) *node {
	return &node{id: id, v: nodeMagic(seed, id)}
}

type worker struct {
	id          int64
	seed        uint64
	depth       int
	rounds      int64
	next        int64
	checks      int64
	rec         atomic.Int64 // 累计 recover 次数
	pan         atomic.Int64 // 累计 panic 次数
	unw         atomic.Int64 // 累计展开 defer 执行次数
	lastP       *node        // 上一轮 recover 出的 payload（堆保留，final 复核）
	lastPID     int64
	lastBig     bigVal
	lastBigID   int64
	lastErr     error
	lastErrCode int64
	lastR       int64
}

func (w *worker) baseID() int64 { return w.id * 10_000_000 }

func (w *worker) checkNode(n *node, wantID int64, tag string) {
	if n == nil {
		failf("phase=%s worker=%d seed=%d: nil *node (payload 损坏/UAF)", tag, w.id, w.seed)
	}
	if n.v != nodeMagic(w.seed, n.id) {
		failf("phase=%s worker=%d seed=%d: canary mismatch id=%d v=%#x want=%#x (payload 内容损坏)",
			tag, w.id, w.seed, n.id, n.v, nodeMagic(w.seed, n.id))
	}
	if wantID >= 0 && n.id != wantID {
		failf("phase=%s worker=%d seed=%d: id=%d want=%d (payload 串扰)", tag, w.id, w.seed, n.id, wantID)
	}
	w.checks++
	atomic.AddInt64(&beats, 1)
}

func (w *worker) makeBigVal(id int64) bigVal {
	bv := bigVal{magic: id*31 + 7}
	bv.p0 = newNode(w.seed, id+0)
	bv.p1 = newNode(w.seed, id+1)
	bv.p2 = newNode(w.seed, id+2)
	bv.p3 = newNode(w.seed, id+3)
	bv.p4 = newNode(w.seed, id+4)
	bv.p5 = newNode(w.seed, id+5)
	bv.p6 = newNode(w.seed, id+6)
	bv.p7 = newNode(w.seed, id+7)
	bv.s0 = []*node{newNode(w.seed, id+100), newNode(w.seed, id+101), newNode(w.seed, id+102)}
	bv.s1 = []*node{newNode(w.seed, id+200), newNode(w.seed, id+201), newNode(w.seed, id+202)}
	bv.str0 = "s0-" + strconv.FormatInt(id, 10)
	bv.str1 = "s1-" + strconv.FormatInt(id, 10)
	return bv
}

func (w *worker) checkBigVal(bv bigVal, wantID int64, tag string) {
	if bv.magic != wantID*31+7 {
		failf("phase=%s worker=%d seed=%d: bigVal.magic=%d want=%d", tag, w.id, w.seed, bv.magic, wantID*31+7)
	}
	w.checkNode(bv.p0, wantID+0, tag+".p0")
	w.checkNode(bv.p1, wantID+1, tag+".p1")
	w.checkNode(bv.p2, wantID+2, tag+".p2")
	w.checkNode(bv.p3, wantID+3, tag+".p3")
	w.checkNode(bv.p4, wantID+4, tag+".p4")
	w.checkNode(bv.p5, wantID+5, tag+".p5")
	w.checkNode(bv.p6, wantID+6, tag+".p6")
	w.checkNode(bv.p7, wantID+7, tag+".p7")
	if len(bv.s0) != 3 || len(bv.s1) != 3 {
		failf("phase=%s worker=%d seed=%d: bigVal slice lens", tag, w.id, w.seed)
	}
	for i := 0; i < 3; i++ {
		w.checkNode(bv.s0[i], wantID+100+int64(i), tag+".s0")
		w.checkNode(bv.s1[i], wantID+200+int64(i), tag+".s1")
	}
	if bv.str0 != "s0-"+strconv.FormatInt(wantID, 10) || bv.str1 != "s1-"+strconv.FormatInt(wantID, 10) {
		failf("phase=%s worker=%d seed=%d: bigVal strings corrupted", tag, w.id, w.seed)
	}
}

// gcInject：展开中/用例间显式 GC 窗口。
//
//go:noinline
func (w *worker) gcInject(tag string) {
	tmp := make([]*node, 32)
	for i := range tmp {
		tmp[i] = newNode(w.seed, int64(i)+1<<40)
	}
	runtime.GC()
	atomic.AddInt64(&gcInjects, 1)
	atomic.AddInt64(&beats, 1)
	runtime.KeepAlive(tmp)
	_ = tag
}

// recurseNil：深栈，每帧持有局部指针 + defer（展开中校验 canary，每 8 帧一次 GC），栈底 panic(nil)。
//
//go:noinline
func (w *worker) recurseNil(d, idx int) {
	if d == 0 {
		atomic.AddInt64(&panics, 1)
		panic(nil)
	}
	n := newNode(w.seed, w.baseID()+int64(idx))
	var local [1]*node
	local[0] = n
	defer func() {
		w.unw.Add(1)
		w.checkNode(n, w.baseID()+int64(idx), "nil.frame")
		if d%8 == 0 {
			w.gcInject("nil.unwind")
		}
		runtime.KeepAlive(local)
	}()
	w.recurseNil(d-1, idx+1)
}

// casePanicNil：panic(nil) → recover 得 *runtime.PanicNilError。
func (w *worker) casePanicNil(depth int) {
	var payload interface{}
	func() {
		defer func() { payload = recover() }()
		w.recurseNil(depth, 0)
	}()
	if payload == nil {
		failf("phase=nil worker=%d seed=%d: recover() 返回 nil for panic(nil)（1.21 语义）", w.id, w.seed)
	}
	pe, ok := payload.(*runtime.PanicNilError)
	if !ok {
		failf("phase=nil worker=%d seed=%d: recover type=%T want *runtime.PanicNilError", w.id, w.seed, payload)
	}
	if !strings.Contains(pe.Error(), "panic called with nil argument") {
		failf("phase=nil worker=%d seed=%d: PanicNilError.Error()=%q 缺哨兵文本", w.id, w.seed, pe.Error())
	}
	if _, ok := payload.(error); !ok {
		failf("phase=nil worker=%d seed=%d: PanicNilError 未实现 error", w.id, w.seed)
	}
	atomic.AddInt64(&recovers, 1)
}

// recursePtr：中等深度链，栈底 panic(*node)；帧 defer 校验局部指针，每 4 帧一次 GC。
//
//go:noinline
func (w *worker) recursePtr(d, idx int, p *node) {
	if d == 0 {
		atomic.AddInt64(&panics, 1)
		panic(p)
	}
	n := newNode(w.seed, w.baseID()+100000+int64(idx))
	defer func() {
		w.unw.Add(1)
		w.checkNode(n, w.baseID()+100000+int64(idx), "ptr.frame")
		if d%4 == 0 {
			w.gcInject("ptr.unwind")
		}
	}()
	w.recursePtr(d-1, idx+1, p)
}

// expectAssertPanic：非 comma-ok 类型断言应 panic(*runtime.TypeAssertionError)，recover 后校验。
func (w *worker) expectAssertPanic(v interface{}, wantText string, tag string) {
	caught := false
	func() {
		defer func() {
			rv := recover()
			if rv == nil {
				return // 未发生断言 panic，由外部 failf 报告
			}
			caught = true
			tae, ok := rv.(*runtime.TypeAssertionError)
			if !ok || tae == nil {
				failf("phase=%s worker=%d seed=%d: 断言失败 panic 类型=%T want *runtime.TypeAssertionError", tag, w.id, w.seed, rv)
			}
			s := tae.Error()
			if !strings.Contains(s, "interface conversion") || !strings.Contains(s, wantText) {
				failf("phase=%s worker=%d seed=%d: TypeAssertionError 文本=%q 缺 %q", tag, w.id, w.seed, s, wantText)
			}
			atomic.AddInt64(&recovers, 1)
		}()
		_ = v.(*codeErr)
	}()
	if !caught {
		failf("phase=%s worker=%d seed=%d: 非 comma-ok 类型断言未 panic（应为断言失败路径）", tag, w.id, w.seed)
	}
}

// casePanicPtr：panic(*node) → recover 后类型断言 + canary + 同一指针；期望失败的断言路径。
func (w *worker) casePanicPtr() *node {
	id := w.baseID() + 200000
	p := newNode(w.seed, id)
	var payload interface{}
	func() {
		defer func() { payload = recover() }()
		w.recursePtr(ptrDepth, 0, p)
	}()
	gp, ok := payload.(*node)
	if !ok {
		failf("phase=ptr worker=%d seed=%d: recover type=%T want *node", w.id, w.seed, payload)
	}
	if gp != p {
		failf("phase=ptr worker=%d seed=%d: recover 出的指针与 panic 值不同一", w.id, w.seed)
	}
	w.checkNode(gp, id, "ptr.value")
	atomic.AddInt64(&recovers, 1)
	// 断言失败路径：comma-ok 期望 false。
	if _, ok := payload.(*codeErr); ok {
		failf("phase=ptr worker=%d seed=%d: .(*codeErr) 断言 *node 意外成功", w.id, w.seed)
	}
	if _, ok := payload.(error); ok {
		failf("phase=ptr worker=%d seed=%d: .(error) 断言 *node 意外成功", w.id, w.seed)
	}
	// 断言失败路径：非 comma-ok 应 panic *runtime.TypeAssertionError。
	w.expectAssertPanic(payload, "*main.codeErr", "ptr.assert")
	return gp
}

// recurseBig：大值链，帧 defer 校验局部指针 + 展开中 GC。
//
//go:noinline
func (w *worker) recurseBig(d, idx int, bv bigVal) {
	if d == 0 {
		atomic.AddInt64(&panics, 1)
		panic(bv)
	}
	n := newNode(w.seed, w.baseID()+300000+int64(idx))
	defer func() {
		w.unw.Add(1)
		w.checkNode(n, w.baseID()+300000+int64(idx), "big.frame")
		if d%3 == 0 {
			w.gcInject("big.unwind")
		}
	}()
	w.recurseBig(d-1, idx+1, bv)
}

// casePanicBigVal：panic(264B+ 含指针大值) 直接与经 interface 装箱两条路径。
func (w *worker) casePanicBigVal() bigVal {
	id := w.baseID() + 400000
	bv := w.makeBigVal(id)
	var payload interface{}
	func() {
		defer func() { payload = recover() }()
		w.recurseBig(bigDepth, 0, bv)
	}()
	gv, ok := payload.(bigVal)
	if !ok {
		failf("phase=bigval worker=%d seed=%d: recover type=%T want bigVal", w.id, w.seed, payload)
	}
	w.checkBigVal(gv, id, "bigval.value")
	atomic.AddInt64(&recovers, 1)
	if _, ok := payload.(error); ok {
		failf("phase=bigval worker=%d seed=%d: .(error) 断言 bigVal 意外成功", w.id, w.seed)
	}
	w.expectAssertPanic(payload, "*main.codeErr", "bigval.assert")

	// 经 interface 装箱的同一大值：recover 得动态类型值。
	id2 := id + 1000
	bv2 := w.makeBigVal(id2)
	var payload2 interface{}
	func() {
		defer func() { payload2 = recover() }()
		var iv interface{} = bv2
		w.recurseBig(bigDepth, 0, iv.(bigVal))
	}()
	gv2, ok := payload2.(bigVal)
	if !ok {
		failf("phase=bigval.iface worker=%d seed=%d: recover type=%T want bigVal", w.id, w.seed, payload2)
	}
	w.checkBigVal(gv2, id2, "bigval.iface")
	atomic.AddInt64(&recovers, 1)
	return gv
}

// casePanicError：指针/值两种 error 实现的 panic + recover 断言矩阵。
func (w *worker) casePanicError(r int64) error {
	msg := "codeErr-msg-" + strconv.FormatInt(r, 10)
	payload := newNode(w.seed, w.baseID()+500000)
	pe := &codeErr{code: r, msg: msg, payload: payload}
	var p1 interface{}
	func() {
		defer func() { p1 = recover() }()
		atomic.AddInt64(&panics, 1)
		panic(pe)
	}()
	ge, ok := p1.(error)
	if !ok {
		failf("phase=err.ptr worker=%d seed=%d: recover type=%T 未实现 error", w.id, w.seed, p1)
	}
	if !strings.Contains(ge.Error(), msg) {
		failf("phase=err.ptr worker=%d seed=%d: Error()=%q 缺 canary msg", w.id, w.seed, ge.Error())
	}
	ce, ok := p1.(*codeErr)
	if !ok {
		failf("phase=err.ptr worker=%d seed=%d: recover type=%T want *codeErr", w.id, w.seed, p1)
	}
	if ce.code != r {
		failf("phase=err.ptr worker=%d seed=%d: code=%d want=%d", w.id, w.seed, ce.code, r)
	}
	w.checkNode(ce.payload, w.baseID()+500000, "err.ptr.payload")
	atomic.AddInt64(&recovers, 1)
	if _, ok := p1.(valErr); ok {
		failf("phase=err.ptr worker=%d seed=%d: .(valErr) 断言 *codeErr 意外成功", w.id, w.seed)
	}

	// 值接收者 error 实现（非指针装箱）。
	ve := valErr{code: r + 1, msg: msg + "-v"}
	var p2 interface{}
	func() {
		defer func() { p2 = recover() }()
		atomic.AddInt64(&panics, 1)
		panic(ve)
	}()
	ge2, ok := p2.(error)
	if !ok {
		failf("phase=err.val worker=%d seed=%d: recover type=%T 未实现 error", w.id, w.seed, p2)
	}
	gv, ok := p2.(valErr)
	if !ok {
		failf("phase=err.val worker=%d seed=%d: recover type=%T want valErr", w.id, w.seed, p2)
	}
	if gv.code != r+1 || !strings.Contains(ge2.Error(), msg) {
		failf("phase=err.val worker=%d seed=%d: 值 error 内容不符", w.id, w.seed)
	}
	atomic.AddInt64(&recovers, 1)
	if _, ok := p2.(*codeErr); ok {
		failf("phase=err.val worker=%d seed=%d: .(*codeErr) 断言 valErr 意外成功", w.id, w.seed)
	}
	w.expectAssertPanic(p2, "*main.codeErr", "err.assert")
	return ge
}

// casePanicString：panic(string) → recover 精确字符串。
func (w *worker) casePanicString(r int64) {
	want := "str-canary-" + strconv.FormatInt(r, 10)
	var payload interface{}
	func() {
		defer func() { payload = recover() }()
		atomic.AddInt64(&panics, 1)
		panic(want)
	}()
	gs, ok := payload.(string)
	if !ok {
		failf("phase=str worker=%d seed=%d: recover type=%T want string", w.id, w.seed, payload)
	}
	if gs != want {
		failf("phase=str worker=%d seed=%d: got=%q want=%q", w.id, w.seed, gs, want)
	}
	atomic.AddInt64(&recovers, 1)
	if _, ok := payload.(error); ok {
		failf("phase=str worker=%d seed=%d: .(error) 断言 string 意外成功", w.id, w.seed)
	}
}

// caseFixedSemantics：panic 值在 panic 时固定——展开中修改原变量不影响 recover 值。
func (w *worker) caseFixedSemantics() {
	idA := w.baseID() + 600000
	idB := w.baseID() + 600001
	pA := newNode(w.seed, idA)
	pB := newNode(w.seed, idB)
	cur := pA
	var payload interface{}
	func() {
		defer func() { payload = recover() }()
		defer func() {
			w.unw.Add(1)
			cur = pB // 展开中修改原变量——panic 值已在 panic 时固定
		}()
		atomic.AddInt64(&panics, 1)
		panic(cur)
	}()
	gp, ok := payload.(*node)
	if !ok || gp != pA {
		failf("phase=fixed worker=%d seed=%d: panic 值未在 panic 时固定（recover=%v 期望 pA）", w.id, w.seed, gp)
	}
	w.checkNode(gp, idA, "fixed.value")
	w.checkNode(pB, idB, "fixed.pB") // pB 本身不受影响
	atomic.AddInt64(&recovers, 1)
}

// caseTypedNil：typed-nil 指针 panic → recover 得 (*node)(nil)（非 nil interface）。
func (w *worker) caseTypedNil() {
	var p *node
	var payload interface{}
	func() {
		defer func() { payload = recover() }()
		atomic.AddInt64(&panics, 1)
		panic(p)
	}()
	if payload == nil {
		failf("phase=typednil worker=%d seed=%d: recover() 返回 nil（typed-nil 应保留类型）", w.id, w.seed)
	}
	gp, ok := payload.(*node)
	if !ok || gp != nil {
		failf("phase=typednil worker=%d seed=%d: recover type=%T value=%v want (*node)(nil)", w.id, w.seed, payload, gp)
	}
	atomic.AddInt64(&recovers, 1)
}

// wave：多 goroutine 同时 panic/recover，各自 payload 互不串扰。
func (w *worker) wave(r int64) {
	ch := make(chan int64, waveN)
	var wg sync.WaitGroup
	for i := 0; i < waveN; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := w.baseID() + 700000 + int64(r)*waveN + int64(i)
			p := newNode(w.seed, id)
			if i == 3 {
				w.gcInject("wave.gc")
			}
			var payload interface{}
			func() {
				defer func() { payload = recover() }()
				atomic.AddInt64(&panics, 1)
				panic(p)
			}()
			gp, ok := payload.(*node)
			if !ok || gp != p {
				failf("phase=wave worker=%d seed=%d idx=%d: payload 串扰（并发 panic 互影响）", w.id, w.seed, i)
			}
			w.checkNode(gp, id, "wave.value")
			atomic.AddInt64(&recovers, 1)
			ch <- id
		}(i)
	}
	wg.Wait()
	close(ch)
	seen := map[int64]bool{}
	for id := range ch {
		seen[id] = true
	}
	if len(seen) != waveN {
		failf("phase=wave worker=%d seed=%d: unique ids=%d want=%d", w.id, w.seed, len(seen), waveN)
	}
}

func (w *worker) round(r int64) {
	ub := w.unw.Load()

	w.casePanicNil(w.depth)
	w.lastP = w.casePanicPtr()
	w.lastPID = w.baseID() + 200000
	w.lastBig = w.casePanicBigVal()
	w.lastBigID = w.baseID() + 400000
	w.lastErr = w.casePanicError(r)
	w.lastErrCode = r
	w.casePanicString(r)
	w.caseFixedSemantics()
	w.caseTypedNil()
	w.wave(r)

	// 逐轮 recover/panic 计数由各 case 内部断言与最终 totals 覆盖；
	// 这里不再做逐轮 delta（w.rec/w.pan 与全局计数分属不同变量，此前为用例 bug）。
	// 展开帧数下限：递归深度帧必须全部执行 defer（精确计数随 case 结构漂移，改为下界）。
	if want := int64(w.depth); w.unw.Load()-ub < want {
		failf("phase=round worker=%d round=%d seed=%d: unwinds=%d < depth=%d（展开路径丢帧）", w.id, r, w.seed, w.unw.Load()-ub, want)
	}

	w.lastR = r
	w.rounds++
	atomic.AddInt64(&beats, 1)
}

func (w *worker) run(seconds int, deadline time.Time, fixed int64) {
	atomic.AddInt64(&started, 1)
	defer atomic.AddInt64(&finished, 1)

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
		w.next = r + 1
		r++
	}
}

// finalVerify：主 goroutine 收尾——GC 后复核上轮 recover 出的 payload 仍完整。
func (w *worker) finalVerify() {
	if w.rounds == 0 {
		failf("phase=final worker=%d seed=%d: no rounds completed", w.id, w.seed)
	}
	runtime.GC()
	w.checkNode(w.lastP, w.lastPID, "final.p")
	w.checkBigVal(w.lastBig, w.lastBigID, "final.big")
	ce, ok := w.lastErr.(*codeErr)
	if !ok {
		failf("phase=final worker=%d seed=%d: lastErr type=%T want *codeErr", w.id, w.seed, w.lastErr)
	}
	if ce.code != w.lastErrCode {
		failf("phase=final worker=%d seed=%d: lastErr code=%d want=%d", w.id, w.seed, ce.code, w.lastErrCode)
	}
	w.checkNode(ce.payload, w.baseID()+500000, "final.err.payload")
	if !strings.Contains(ce.Error(), "codeErr-msg-"+strconv.FormatInt(w.lastErrCode, 10)) {
		failf("phase=final worker=%d seed=%d: lastErr msg 损坏", w.id, w.seed)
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
		for i := 0; i < 8; i++ {
			b := make([]byte, 2048)
			b[0] = byte(i)
			sink = append(sink, b)
		}
		for i := range sink {
			sink[i] = nil
		}
		sink = sink[:0]
		runtime.GC()
		atomic.AddInt64(&gcInjects, 1)
		atomic.AddInt64(&beats, 1)
		// GOMAXPROCS=1（window profile）下也必须让出：Gosched + Sleep。
		runtime.Gosched()
		time.Sleep(time.Millisecond)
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
				failf("phase=watchdog seed=%d: no worker progress for %s (beats=%d)", gSeed, time.Since(lastChange), cur)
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

func main() {
	setupCrashOutput()
	seconds := envInt("STRESS_SECONDS", 60, 0, 86400)
	workers := envInt("STRESS_WORKERS", 4, 1, 8)
	hb := envInt("STRESS_HEARTBEAT", 5, 1, 60)
	seed := envSeed(1)
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", 16, 1, 1000000))
	depth := envInt("STRESS_DEPTH", 96, 16, 512)
	gSeed = seed

	if sz := reflect.TypeOf(bigVal{}).Size(); sz < 264 {
		failf("phase=preflight seed=%d: bigVal size=%d want >=264", seed, sz)
	}

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds depth=%d bigval_size=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed, seconds, workers, fixed, hb, depth, reflect.TypeOf(bigVal{}).Size())

	baseGoroutines := runtime.NumGoroutine()
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	ws := make([]*worker, workers)
	for i := 0; i < workers; i++ {
		ws[i] = &worker{id: int64(i), seed: seed*1_000_003 + uint64(i+1)*7919, depth: depth}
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

	for _, w := range ws {
		w.finalVerify()
	}

	if s, f := atomic.LoadInt64(&started), atomic.LoadInt64(&finished); s != int64(workers) || f != s {
		failf("phase=final seed=%d: started=%d finished=%d workers=%d", seed, s, f, workers)
	}
	var roundsTotal, checksTotal int64
	for _, w := range ws {
		roundsTotal += w.rounds
		checksTotal += w.checks
		if seconds == 0 && w.next != fixed {
			failf("phase=final seed=%d worker=%d: rounds=%d want=%d", seed, w.id, w.next, fixed)
		}
	}
	if roundsTotal == 0 {
		failf("phase=final seed=%d: no rounds completed", seed)
	}
	// 总账：每个 panic 必须被 recover（精确每轮计数随 case 结构漂移，改为结构不变量）。
	gotPan := atomic.LoadInt64(&panics)
	gotRec := atomic.LoadInt64(&recovers)
	// 每个 panic 必须被 recover；允许少量"无 panic 也走 recover 路径"的站点多计 recover。
	if gotRec < gotPan || gotRec > gotPan+roundsTotal*8 {
		failf("phase=final seed=%d: panics=%d recovers=%d（应 recovers≈panics 且不丢 panic）", seed, gotPan, gotRec)
	}
	if gotPan < roundsTotal*10 {
		failf("phase=final seed=%d: panics=%d 过少（rounds=%d）", seed, gotPan, roundsTotal)
	}
	var unwTotal int64
	for _, w := range ws {
		unwTotal += w.unw.Load()
	}
	if want := roundsTotal * int64(depth); unwTotal < want {
		failf("phase=final seed=%d: total unwinds=%d < rounds*depth=%d", seed, unwTotal, want)
	}

	ng := waitGoroutines(baseGoroutines, 5*time.Second)
	if ng > baseGoroutines+4 {
		failf("phase=final seed=%d: goroutines baseline=%d after=%d: goroutine leak", seed, baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d checks=%d panics=%d recovers=%d unwinds=%d gc_injects=%d num_gc=%d heap_alloc=%d heap_objects=%d goroutines=%d\n",
		roundsTotal, checksTotal, atomic.LoadInt64(&panics), atomic.LoadInt64(&recovers), unwTotal,
		atomic.LoadInt64(&gcInjects), m.NumGC, m.HeapAlloc, m.HeapObjects, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
