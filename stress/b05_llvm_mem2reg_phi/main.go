// B05: mem2reg × lifetime phi（P1，covers [L17,L11]）。
//
// 根因族（LLVM#191909 → 两轮 revert → 9073b4d71/#224617 修复，Google/ROCm 下游被炸两轮）：
// PromoteMemToReg 删除被提升 alloca 的 lifetime 标记时需插 store undef 表达"未定义初值"，
// 实现缺陷使 join 处 phi 拿到错误初值/残留值。gollvm 对 Go 非逃逸栈对象插 lifetime.start/end，
// 标量/单指针局部正是 mem2reg 的首要提升对象——本场景把大量这类局部（int/uint64/*node/
// string/interface，8–16 个）经 if/switch 分支赋不同值，join 后 noinline GC + 全量按分支
// 期望校验（未走分支的局部必须零值），GC 后值不变；崩溃（溢出槽扫到陈旧指针）即命中。
//
// 三种 CFG 变体（每轮按 seed 轮换，任意连续 3 轮全覆盖）：
//   0 phiIfElse：12 个局部 × 3 路分支各赋不同值（部分分支保持零值），join 后 GC + 全量校验；
//   1 phiLoop：循环载体 phi（跨迭代累加/条件更新）+ 循环内分支 phi 混合，循环体内穿插 GC；
//   2 phiNested：分支内先赋值再调用 gcHelper（phi 值在调用点存活）+ 嵌套分支（if/switch 内嵌）。
//
// 与 v05 差异（同族不同机制面）：v05 打"zero-point 未支配未初始化路径上的 safepoint"
// （栈图/清零点，条件初始化 + 未赋值分支）；b05 打"标量提升 + phi + lifetime 标记删除"
// （SSA 层 mem2reg 路径）——形态同为条件初始化，但 b05 的局部全部在 join 前已按分支
// 赋值或保持零值，不依赖未初始化窗口，缺陷信号来自 phi 错值/未定义初值泄漏。
//
// 官方 Go 1.24.1 为合法程序、恒 PASS；CoreGoLLVM 上任何 phi 错值/canary 失配/崩溃即命中。
package main

import (
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const (
	scenario = "b05_llvm_mem2reg_phi"

	varIfElse = 0 // 3 路分支 × 12 局部，join 后 GC + 全量校验
	varLoop   = 1 // 循环载体 phi + 分支 phi 混合，循环体内穿插 GC
	varNested = 2 // 分支内先赋值再调用 + 嵌套分支
	variantN  = 3
	branchN   = 3

	youngN = 8

	tagYoung int64 = 1
	tagOld   int64 = 2
)

// node 的 v 是 canary；每次访问都要求 v == nodeMagic(seed,id)。
type node struct {
	id  int64
	v   uint64
	tag int64
}

type worker struct {
	id   int64
	seed uint64

	youngBase int64

	next   int64
	rounds int64
	checks int64

	seenVariant uint64 // 3 变体覆盖
	seenBranch  uint64 // 3 分支覆盖
	seenEven    uint64 // 嵌套变体 r%2 覆盖
	seenR3      uint64 // 嵌套变体 r%3 覆盖
}

var (
	beats    int64
	gcCycles int64
	started  int64
	finished int64
	gSeed    uint64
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

func nodeMagic(seed uint64, id int64) uint64 {
	x := seed*0x9E3779B97F4A7C15 + uint64(id)*0xBF58476D1CE4E5B9
	x ^= x >> 30
	x *= 0x94D049BB133111EB
	x ^= x >> 31
	return x | 1
}

func checkNode(w *worker, n *node, wantID, wantTag int64, where string) {
	if n == nil {
		failf("scenario=%s phase=%s worker=%d seed=%d: nil node (want id=%d): UAF/漏扫描",
			scenario, where, w.id, w.seed, wantID)
	}
	if n.id != wantID || n.v != nodeMagic(w.seed, wantID) || n.tag != wantTag {
		failf("scenario=%s phase=%s worker=%d seed=%d: canary id=%d want=%d v=%#x want=%#x tag=%d want=%d (漏扫描/UAF)",
			scenario, where, w.id, w.seed, n.id, wantID, n.v, nodeMagic(w.seed, wantID), n.tag, wantTag)
	}
}

// gcHelper：noinline safepoint（内部 runtime.GC）——溢出到栈槽的 phi 值在此被扫描/校验。
//
//go:noinline
func gcHelper(seed uint64, r int64, where string) {
	runtime.GC()
	p := &node{id: -1 - r, v: nodeMagic(seed, -1-r), tag: tagOld}
	if p.v != nodeMagic(seed, p.id) {
		failf("scenario=%s phase=gcHelper where=%s seed=%d: 自检 canary", scenario, where, seed)
	}
	runtime.KeepAlive(p)
	_ = where
}

// ---------- 校验辅助（每分支独立期望） ----------

func chkI64(w *worker, r int64, phase string, branch int, name string, got, want int64) int64 {
	if got != want {
		failf("scenario=%s phase=%s worker=%d round=%d seed=%d branch=%d: 局部 %s=%d want=%d (phi 错值/初值未定义)",
			scenario, phase, w.id, r, w.seed, branch, name, got, want)
	}
	return 1
}

func chkPtr(w *worker, r int64, phase string, branch int, name string, got, want *node) int64 {
	if got != want {
		failf("scenario=%s phase=%s worker=%d round=%d seed=%d branch=%d: 局部 %s=%p want=%p (phi 错值/陈旧指针)",
			scenario, phase, w.id, r, w.seed, branch, name, got, want)
	}
	return 1
}

func chkStr(w *worker, r int64, phase string, branch int, name string, got, want string) int64 {
	if got != want {
		failf("scenario=%s phase=%s worker=%d round=%d seed=%d branch=%d: 局部 %s=%q want=%q (phi 错值)",
			scenario, phase, w.id, r, w.seed, branch, name, got, want)
	}
	return 1
}

func chkAny(w *worker, r int64, phase string, branch int, name string, got, want any) int64 {
	if got != want {
		failf("scenario=%s phase=%s worker=%d round=%d seed=%d branch=%d: 局部 %s=%v want=%v (phi 错值)",
			scenario, phase, w.id, r, w.seed, branch, name, got, want)
	}
	return 1
}

// ---------- 变体 0：12 个局部 × 3 路分支，join 后 GC + 全量校验 ----------

//go:noinline
func phiIfElse(w *worker, r int64, branch int, young []*node) int64 {
	var a0, a1, a2, a3 int64
	var p0, p1, p2, p3 *node
	var s0, s1 string
	var x0, x1 any
	switch branch {
	case 0:
		a0, a1 = r+10, r+11
		p0, p1 = young[0], young[3]
		s0 = "b05:a"
		x0 = young[7]
	case 1:
		a0, a1, a2 = r+20, r+21, r+22
		p0, p1, p2 = young[1], young[4], young[5]
		s0, s1 = "b05:b", "b05:c"
		x1 = young[5]
	default:
		a0, a2, a3 = r+30, r+32, r+33
		p0, p2, p3 = young[2], young[6], young[7]
		s1 = "b05:d"
		x0, x1 = young[6], young[4]
	}
	gcHelper(w.seed, r, "b05.ifelse.join")
	return verifyIfElse(w, r, branch, a0, a1, a2, a3, p0, p1, p2, p3, s0, s1, x0, x1, young)
}

//go:noinline
func verifyIfElse(w *worker, r int64, branch int, a0, a1, a2, a3 int64, p0, p1, p2, p3 *node, s0, s1 string, x0, x1 any, young []*node) int64 {
	var wantA0, wantA1, wantA2, wantA3 int64
	var wantP0, wantP1, wantP2, wantP3 *node
	var wantS0, wantS1 string
	var wantX0, wantX1 any
	switch branch {
	case 0:
		wantA0, wantA1 = r+10, r+11
		wantP0, wantP1 = young[0], young[3]
		wantS0 = "b05:a"
		wantX0 = young[7]
	case 1:
		wantA0, wantA1, wantA2 = r+20, r+21, r+22
		wantP0, wantP1, wantP2 = young[1], young[4], young[5]
		wantS0, wantS1 = "b05:b", "b05:c"
		wantX1 = young[5]
	default:
		wantA0, wantA2, wantA3 = r+30, r+32, r+33
		wantP0, wantP2, wantP3 = young[2], young[6], young[7]
		wantS1 = "b05:d"
		wantX0, wantX1 = young[6], young[4]
	}
	var checks int64
	checks += chkI64(w, r, "ifelse.join", branch, "a0", a0, wantA0)
	checks += chkI64(w, r, "ifelse.join", branch, "a1", a1, wantA1)
	checks += chkI64(w, r, "ifelse.join", branch, "a2", a2, wantA2)
	checks += chkI64(w, r, "ifelse.join", branch, "a3", a3, wantA3)
	checks += chkPtr(w, r, "ifelse.join", branch, "p0", p0, wantP0)
	checks += chkPtr(w, r, "ifelse.join", branch, "p1", p1, wantP1)
	checks += chkPtr(w, r, "ifelse.join", branch, "p2", p2, wantP2)
	checks += chkPtr(w, r, "ifelse.join", branch, "p3", p3, wantP3)
	checks += chkStr(w, r, "ifelse.join", branch, "s0", s0, wantS0)
	checks += chkStr(w, r, "ifelse.join", branch, "s1", s1, wantS1)
	checks += chkAny(w, r, "ifelse.join", branch, "x0", x0, wantX0)
	checks += chkAny(w, r, "ifelse.join", branch, "x1", x1, wantX1)
	return checks
}

// ---------- 变体 1：循环载体 phi + 分支 phi 混合，循环体内穿插 GC ----------

//go:noinline
func phiLoop(w *worker, r int64, branch int, young []*node) int64 {
	var acc, acc2 int64
	var u0 uint64
	var p0, p1 *node
	var s0 string
	var x0 any
	n := 3 + branch%3 // 3..5 次迭代：循环载体 trip count 随 branch
	for i := 0; i < n; i++ {
		acc += r + int64(i) // 循环载体 phi（跨迭代累加）
		switch (i + branch) % 4 {
		case 0:
			p0 = young[i%youngN] // 循环载体 phi（条件更新，间隔迭代）
			s0 = "b05:loop" + strconv.Itoa(i)
			acc2 += 1000 + int64(i)
		case 1:
			p1 = young[(i+3)%youngN]
		default:
			// 未走分支：p0/p1/s0/acc2 在该迭代保持原值（部分 branch 全程不触发 → 零值）
		}
		u0 = uint64(acc)*0x9E3779B97F4A7C15 + uint64(i)
		if i == n/2 {
			x0 = young[7]
		}
		if i%2 == 1 {
			gcHelper(w.seed, r, "b05.loop.body") // 循环内 GC：溢出的循环载体 phi 被扫描
		}
	}
	gcHelper(w.seed, r, "b05.loop.join")

	// 期望：独立重算循环算术（不读局部）。
	var wantAcc, wantAcc2 int64
	var wantU0 uint64
	var wantP0, wantP1 *node
	wantS := ""
	for i := 0; i < n; i++ {
		wantAcc += r + int64(i)
		if (i+branch)%4 == 0 {
			wantP0 = young[i%youngN]
			wantS = "b05:loop" + strconv.Itoa(i)
			wantAcc2 += 1000 + int64(i)
		} else if (i+branch)%4 == 1 {
			wantP1 = young[(i+3)%youngN]
		}
		wantU0 = uint64(wantAcc)*0x9E3779B97F4A7C15 + uint64(i)
	}
	var checks int64
	checks += chkI64(w, r, "loop.join", branch, "acc", acc, wantAcc)
	checks += chkI64(w, r, "loop.join", branch, "acc2", acc2, wantAcc2)
	if u0 != wantU0 {
		failf("scenario=%s phase=loop.join worker=%d round=%d seed=%d branch=%d: 局部 u0=%#x want=%#x (phi 错值)", scenario, w.id, r, w.seed, branch, u0, wantU0)
	}
	checks++
	checks += chkPtr(w, r, "loop.join", branch, "p0", p0, wantP0)
	checks += chkPtr(w, r, "loop.join", branch, "p1", p1, wantP1)
	checks += chkStr(w, r, "loop.join", branch, "s0", s0, wantS)
	checks += chkAny(w, r, "loop.join", branch, "x0", x0, young[7])
	return checks
}

// ---------- 变体 2：分支内先赋值再调用（phi 值在调用点存活）+ 嵌套分支 ----------

//go:noinline
func phiNested(w *worker, r int64, branch int, young []*node) int64 {
	var a0, a1 int64
	var p0, p1 *node
	var s0 string
	var x0 any
	if branch == 0 {
		a0 = r + 40
		p0 = young[0]
		gcHelper(w.seed, r, "b05.nested.b0.call") // 分支内先赋值再调用：phi 值在调用点存活
		if r%2 == 0 {
			s0 = "n0:e"
			x0 = young[1]
		} else {
			a1 = r + 41
			gcHelper(w.seed, r, "b05.nested.b0.inner") // 嵌套分支内再 GC
		}
	} else if branch == 1 {
		switch r % 3 {
		case 0:
			a0 = r + 50
			p1 = young[2]
			gcHelper(w.seed, r, "b05.nested.b1.c0")
		case 1:
			a1 = r + 51
			s0 = "n1:one"
			x0 = young[3]
		default:
			p0 = young[4]
			gcHelper(w.seed, r, "b05.nested.b1.c2")
		}
	} else {
		a0, a1 = r+60, r+61
		p0, p1 = young[5], young[6]
		s0 = "n2"
		x0 = young[7]
		gcHelper(w.seed, r, "b05.nested.b2.call")
	}
	gcHelper(w.seed, r, "b05.nested.join")
	return verifyNested(w, r, branch, a0, a1, p0, p1, s0, x0, young)
}

//go:noinline
func verifyNested(w *worker, r int64, branch int, a0, a1 int64, p0, p1 *node, s0 string, x0 any, young []*node) int64 {
	var wantA0, wantA1 int64
	var wantP0, wantP1 *node
	wantS := ""
	var wantX any
	switch branch {
	case 0:
		wantA0 = r + 40
		wantP0 = young[0]
		if r%2 == 0 {
			wantS = "n0:e"
			wantX = young[1]
		} else {
			wantA1 = r + 41
		}
	case 1:
		switch r % 3 {
		case 0:
			wantA0 = r + 50
			wantP1 = young[2]
		case 1:
			wantA1 = r + 51
			wantS = "n1:one"
			wantX = young[3]
		default:
			wantP0 = young[4]
		}
	default:
		wantA0, wantA1 = r+60, r+61
		wantP0, wantP1 = young[5], young[6]
		wantS = "n2"
		wantX = young[7]
	}
	var checks int64
	checks += chkI64(w, r, "nested.join", branch, "a0", a0, wantA0)
	checks += chkI64(w, r, "nested.join", branch, "a1", a1, wantA1)
	checks += chkPtr(w, r, "nested.join", branch, "p0", p0, wantP0)
	checks += chkPtr(w, r, "nested.join", branch, "p1", p1, wantP1)
	checks += chkStr(w, r, "nested.join", branch, "s0", s0, wantS)
	checks += chkAny(w, r, "nested.join", branch, "x0", x0, wantX)
	return checks
}

// dirtyPhi 用同形局部（新鲜短命对象）刷满栈帧，帧内最后 runtime.GC() 把这些对象
// 清扫成悬挂（局部已死、帧字节不变）；随后 phi 帧复用这些字时，若被提升 alloca 的
// 初值/store 被错误删除，槽位残留陈旧指针被 GC 扫到（崩溃）或被零值/期望校验命中。
//
//go:noinline
func dirtyPhi(seed uint64, r int64) uint64 {
	var a0, a1, a2, a3 int64
	var p0, p1, p2, p3 *node
	var s0, s1 string
	var x0, x1 any
	a0, a1, a2, a3 = r+7, r+8, r+9, r+10
	p0 = &node{id: -1000 - r, v: nodeMagic(seed, -1000-r), tag: tagOld}
	p1 = &node{id: -1001 - r, v: nodeMagic(seed, -1001-r), tag: tagOld}
	p2 = &node{id: -1002 - r, v: nodeMagic(seed, -1002-r), tag: tagOld}
	p3 = &node{id: -1003 - r, v: nodeMagic(seed, -1003-r), tag: tagOld}
	s0 = "b05:dirty:0:" + strconv.FormatInt(r, 10)
	s1 = "b05:dirty:1:" + strconv.FormatInt(r, 10)
	x0 = p0
	x1 = p1
	sum := uint64(a0+a1+a2+a3) + uint64(len(s0)+len(s1)) + p2.v + p3.v
	if n, ok := x0.(*node); ok {
		sum += n.v
	}
	if n, ok := x1.(*node); ok {
		sum += n.v
	}
	runtime.GC() // 本帧局部在此 safepoint 已死 → 帧内指针全部成为悬挂
	return sum
}

//go:noinline
func (w *worker) round(r int64) {
	youngBase := w.youngBase + r*4096
	young := make([]*node, youngN)
	for i := 0; i < youngN; i++ {
		id := youngBase + int64(i)
		young[i] = &node{id: id, v: nodeMagic(w.seed, id), tag: tagYoung}
	}
	_ = dirtyPhi(w.seed, r)

	variant := int((uint64(r) + w.seed) % variantN)
	branch := int((uint64(r)*5 + w.seed) % branchN)
	w.seenVariant |= 1 << uint(variant)
	w.seenBranch |= 1 << uint(branch)
	if r%2 == 0 {
		w.seenEven |= 1
	} else {
		w.seenEven |= 2
	}
	w.seenR3 |= 1 << uint(r%3)

	var checks int64
	switch variant {
	case varIfElse:
		checks += phiIfElse(w, r, branch, young)
	case varLoop:
		checks += phiLoop(w, r, branch, young)
	case varNested:
		checks += phiNested(w, r, branch, young)
	}

	// phi 帧内 GC 后 young 节点必须完好（根 = phi 帧局部/本帧 slice）。
	for i := 0; i < youngN; i++ {
		checkNode(w, young[i], youngBase+int64(i), tagYoung, "b05.post-round")
	}
	w.checks += checks + youngN
	if r%4 == 0 {
		runtime.GC()
	}
	w.rounds++
	w.next = r + 1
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
		r++
	}
	runtime.GC()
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
				failf("scenario=%s phase=watchdog seed=%d: no worker progress for %s (beats=%d)", scenario, gSeed, time.Since(lastChange), cur)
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
	workers := envInt("STRESS_WORKERS", 4, 1, 32)
	hb := envInt("STRESS_HEARTBEAT", 5, 1, 60)
	seed := envSeed(1)
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", 32, 1, 1000000))
	gSeed = seed

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds variants=%d branches=%d locals=12\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0),
		seed, seconds, workers, fixed, hb, variantN, branchN)

	baseGoroutines := runtime.NumGoroutine()
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	ws := make([]*worker, workers)
	for i := 0; i < workers; i++ {
		ws[i] = &worker{
			id:        int64(i),
			seed:      seed*1_000_003 + uint64(i+1)*7919,
			youngBase: (int64(i) + 1) << 40,
		}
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
		failf("scenario=%s phase=final seed=%d: started=%d finished=%d workers=%d", scenario, seed, s, f, workers)
	}

	var roundsTotal, checks int64
	for _, w := range ws {
		roundsTotal += w.rounds
		checks += w.checks
		if seconds == 0 && w.next != fixed {
			failf("scenario=%s phase=final seed=%d worker=%d: rounds=%d want=%d", scenario, seed, w.id, w.next, fixed)
		}
		// 固定轮数 >= 3 时：3 变体、3 分支、嵌套子条件（r%2、r%3）必须全覆盖。
		if seconds == 0 && fixed >= 3 {
			if w.seenVariant != 0b111 {
				failf("scenario=%s phase=final seed=%d worker=%d: variant coverage=%#x want=0b111 (变体未全覆盖)", scenario, seed, w.id, w.seenVariant)
			}
			if w.seenBranch != 0b111 {
				failf("scenario=%s phase=final seed=%d worker=%d: branch coverage=%#x want=0b111 (分支未全覆盖)", scenario, seed, w.id, w.seenBranch)
			}
			if w.seenEven != 0b11 {
				failf("scenario=%s phase=final seed=%d worker=%d: r%%2 coverage=%#x want=0b11 (嵌套路径未全覆盖)", scenario, seed, w.id, w.seenEven)
			}
			if w.seenR3 != 0b111 {
				failf("scenario=%s phase=final seed=%d worker=%d: r%%3 coverage=%#x want=0b111 (嵌套路径未全覆盖)", scenario, seed, w.id, w.seenR3)
			}
		}
	}
	if roundsTotal == 0 {
		failf("scenario=%s phase=final seed=%d: no rounds completed", scenario, seed)
	}

	ng := waitGoroutines(baseGoroutines, 5*time.Second)
	if ng > baseGoroutines+4 {
		failf("scenario=%s phase=final seed=%d: goroutines baseline=%d after=%d: goroutine leak", scenario, seed, baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d checks=%d workers=%d gc_churn=%d heap_alloc=%d heap_objects=%d num_gc=%d goroutines=%d\n",
		roundsTotal, checks, workers, atomic.LoadInt64(&gcCycles), m.HeapAlloc, m.HeapObjects, m.NumGC, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
