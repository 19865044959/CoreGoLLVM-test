// V02: 命名结果槽——首个 safepoint 前从未写入（P0，covers L17/L18）。
// goret 根因族的其余形态（stress_batch8 v02）：g-series 是"defer 写入后"，本场景
// 是"从未写"路径——函数体先 GC 若干次（命名结果槽入口零化必须在首个 safepoint
// 前完成），再 panic 或 return：
//   - panic 路径：func f(seed) (r *node, b Big, s string, sl []*node) 先 gcGate×3
//     再 panic(vPanic)；defer 内 recover 后读取 r/b/s/sl——必须全部是零值
//     （r==nil、Big 指针字段全 nil、s==""、sl==nil）——槽未清零（脏值泄漏）即现形；
//   - 部分写入变体：用 (r+seed) 奇偶分支——偶分支先写 r 再 GC 再 panic
//     （r 已写、b/s/sl 未写的半写窗口），recover 后按分支校验 r 应非 nil 且
//     canary 完整 / 应 nil；
//   - return 路径：函数先 GC 再 return（不 panic）——返回值必须全零
//     （Go 规范：命名结果入口零化，uninitialized results are zero）；
//   - recover 后返回前再 gcGate()：槽内容（含已写 r）在返回路径上仍须可扫；
//   - 每轮 gcChurn 并行；panic 序列自身含分配/栈展开，与并发 GC 交错。
//
// 官方 Go 恒 PASS；崩溃 = 编译器 bug（命名结果槽未入口清零/栈图漏标）；
// FAIL 零值/canary = 确定性 UAF（未写槽泄漏脏指针或已写值被破坏）。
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
	scenario = "v02_namedret_prewrite_gc"

	bigPtrs  = 16
	bigWords = 8
	bigPad   = 7 // Big = 128+64+8+8+56 = 264B（33 words；17 个指针字段）

	preGC = 3 // panic/return 前显式 GC 次数

	roundStride = 50_000

	offP = 0
	offZ = 10_000
)

type node struct {
	id  int64
	v   int64
	pad [2]uint64
}

// nodeMagic 与 y01/u01 一致：canary 由 (seed,id) 决定，任何回收/复用都会失配。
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

// Big：264B，17 个指针字段（16 前置 + 尾指针）。
type Big struct {
	Ptrs  [bigPtrs]*node
	Words [bigWords]uint64
	Tail  *node
	Seq   int64
	Pad   [bigPad]uint64
}

// vPanic：panic payload canary（recover 后校验 code/seed）。
type vPanic struct {
	code int64
	seed uint64
}

var (
	gBeats    int64
	gChecks   int64
	gGates    int64
	gGcChurn  int64
	gRecover  int64
	gStarted  int64
	gFinished int64
	gSeed     uint64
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

// gcGate：noinline helper 承载 GC——调用点的 caller 帧 liveness/栈图是
// 被测对象（扫描窗口精确落在 helper 调用点）。
//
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
			// GOMAXPROCS=1（window profile）：必须 Gosched+1ms sleep，
			// 否则 churn 抢占 P 饿死 worker/watchdog。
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

// ---------------------------------------------------------------- 核心

//go:noinline
func mkNode(seed uint64, id int64) *node {
	return &node{id: id, v: nodeMagic(seed, id)}
}

//go:noinline
func checkNode(n *node, seed uint64, wantID int64, phase string) {
	if n == nil {
		failf("phase=%s: nil *node want id=%d (UAF/栈图漏标)", phase, wantID)
	}
	if n.id != wantID || n.v != nodeMagic(seed, n.id) {
		failf("phase=%s: canary mismatch id=%d want=%d v=%#x want=%#x (UAF/复用)",
			phase, n.id, wantID, n.v, nodeMagic(seed, wantID))
	}
	atomic.AddInt64(&gChecks, 1)
	runtime.KeepAlive(n)
}

// checkZeroBig：命名结果 Big 必须全零（未写路径零值断言——槽未清零即现形）。
//
//go:noinline
func checkZeroBig(b Big, phase string) {
	for i := range b.Ptrs {
		if b.Ptrs[i] != nil {
			failf("phase=%s: Ptrs[%d]=%p want=nil（未写路径命名结果槽未清零）", phase, i, b.Ptrs[i])
		}
	}
	if b.Tail != nil {
		failf("phase=%s: Tail=%p want=nil（未写路径命名结果槽未清零）", phase, b.Tail)
	}
	for i := range b.Words {
		if b.Words[i] != 0 {
			failf("phase=%s: Words[%d]=%#x want=0（未写路径命名结果槽未清零）", phase, i, b.Words[i])
		}
	}
	if b.Seq != 0 {
		failf("phase=%s: Seq=%d want=0（未写路径命名结果槽未清零）", phase, b.Seq)
	}
	runtime.KeepAlive(&b)
}

// v2panic：函数体先 GC 若干次再 panic。命名结果槽在首个 safepoint 前未写
// （writeFirst 分支仅 r 已写）——GC 期间槽被扫描的窗口。defer 内 recover 后
// 读取 r/b/s/sl 按分支校验；recover 后返回前再 gcGate()。
//
//go:noinline
func v2panic(seed uint64, base int64, writeFirst bool) (r *node, b Big, s string, sl []*node) {
	defer func() {
		p := recover()
		if p == nil {
			failf("phase=v02.panic: 未触发 panic (writeFirst=%v)", writeFirst)
		}
		pp, ok := p.(vPanic)
		if !ok {
			failf("phase=v02.panic: payload 类型=%T want=vPanic", p)
		}
		if pp.code != base+7777 || pp.seed != seed {
			failf("phase=v02.panic: payload canary code=%d seed=%d want=%d/%d", pp.code, pp.seed, base+7777, seed)
		}
		if writeFirst {
			checkNode(r, seed, base+100, "v02.panic.defer.r")
		} else if r != nil {
			failf("phase=v02.panic.defer: r=%p want=nil（未写路径必须零值）", r)
		}
		checkZeroBig(b, "v02.panic.defer.b")
		if s != "" {
			failf("phase=v02.panic.defer: s=%q want=\"\"（未写路径必须零值）", s)
		}
		if sl != nil {
			failf("phase=v02.panic.defer: sl len=%d want=nil（未写路径必须零值）", len(sl))
		}
		gcGate() // recover 后、返回前：槽内容（含已写 r）仍须可扫
		atomic.AddInt64(&gRecover, 1)
	}()
	if writeFirst {
		r = mkNode(seed, base+100) // 部分写入：仅 r（半写窗口）
	}
	for i := 0; i < preGC; i++ {
		gcGate() // 首个 safepoint 前 GC：命名结果槽未写（或仅 r 已写）
	}
	panic(vPanic{code: base + 7777, seed: seed})
}

//go:noinline
func leafPanic(w *worker, seed uint64, base int64, writeFirst bool) {
	r, b, s, sl := v2panic(seed, base, writeFirst)
	gcGate() // 调用方拿到后立即 GC 再校验
	if writeFirst {
		checkNode(r, seed, base+100, "v02.panic.caller.r")
	} else if r != nil {
		failf("phase=v02.panic.caller: r=%p want=nil（未写路径必须零值）", r)
	}
	checkZeroBig(b, "v02.panic.caller.b")
	if s != "" {
		failf("phase=v02.panic.caller: s=%q want=\"\"（未写路径必须零值）", s)
	}
	if sl != nil {
		failf("phase=v02.panic.caller: sl len=%d want=nil（未写路径必须零值）", len(sl))
	}
}

// v2zeroRet：函数先 GC 再 return（不 panic）——返回值必须为零值
// （Go 规范：命名结果入口零化）。
//
//go:noinline
func v2zeroRet(seed uint64, base int64) (r *node, b Big, s string, sl []*node) {
	for i := 0; i < preGC; i++ {
		gcGate() // 未写任何结果：首个 safepoint 前命名结果槽必须已零化
	}
	return
}

//go:noinline
func leafZeroRet(w *worker, seed uint64, base int64) {
	r, b, s, sl := v2zeroRet(seed, base)
	gcGate() // 调用方拿到后立即 GC 再校验
	if r != nil {
		failf("phase=v02.zeroret: r=%p want=nil（未写路径必须零值）", r)
	}
	checkZeroBig(b, "v02.zeroret.b")
	if s != "" {
		failf("phase=v02.zeroret: s=%q want=\"\"（未写路径必须零值）", s)
	}
	if sl != nil {
		failf("phase=v02.zeroret: sl len=%d want=nil（未写路径必须零值）", len(sl))
	}
}

// ---------------------------------------------------------------- worker

type worker struct {
	id     int64
	seed   uint64
	base0  int64
	rounds int64
}

func (w *worker) round(r int64) {
	base := w.base0 + r*roundStride
	// (r+seed) 奇偶分支：覆盖"先写 r 再 panic"与"不写直接 panic"两条路径。
	writeFirst := (r+int64(w.seed))%2 == 0
	leafPanic(w, w.seed, base+offP, writeFirst)
	leafZeroRet(w, w.seed, base+offZ)
	w.rounds++
	atomic.AddInt64(&gBeats, 1)
}

func (w *worker) run(seconds int, deadline time.Time, fixed int64) {
	atomic.AddInt64(&gStarted, 1)
	defer atomic.AddInt64(&gFinished, 1)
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
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", 60, 1, 1000000))
	gSeed = seed

	if sz := reflect.TypeOf(Big{}).Size(); sz < 256 {
		failf("phase=preflight: Big size=%d want >=256", sz)
	}

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds big_size=%d pre_gc=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0),
		seed, seconds, workers, fixed, hb, reflect.TypeOf(Big{}).Size(), preGC)
	fmt.Printf("scenario=%s phase=preflight note=namedret_prewrite_gc; variants=gc_then_panic_recover,gc_then_partial_write_r_then_panic,gc_then_return_zero\n", scenario)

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
			id:    int64(i),
			seed:  seed*1_000_003 + uint64(i+1)*7919,
			base0: int64(i)*1_000_000_000 + 1_000_000,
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
	if s, f := atomic.LoadInt64(&gStarted), atomic.LoadInt64(&gFinished); s != int64(workers) || f != s {
		failf("phase=final: workers started=%d finished=%d want=%d", s, f, workers)
	}
	if atomic.LoadInt64(&gChecks) == 0 {
		failf("phase=final: 没有执行 canary 校验")
	}
	if want := rounds; atomic.LoadInt64(&gRecover) != want {
		failf("phase=final: panic/recover 路径=%d want=%d", atomic.LoadInt64(&gRecover), want)
	}

	runtime.GC()
	runtime.GC()
	ng := waitBaseline(baseGoroutines, 6, 5*time.Second)
	if ng > baseGoroutines+4 {
		failf("phase=final: goroutines baseline=%d after=%d: goroutine 泄漏", baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d canary_checks=%d gates=%d gc_churn=%d recovers=%d num_gc=%d heap_alloc=%d heap_objects=%d goroutines_start=%d goroutines_final=%d\n",
		rounds, atomic.LoadInt64(&gChecks), atomic.LoadInt64(&gGates),
		atomic.LoadInt64(&gGcChurn), atomic.LoadInt64(&gRecover),
		m.NumGC, m.HeapAlloc, m.HeapObjects, baseGoroutines, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
