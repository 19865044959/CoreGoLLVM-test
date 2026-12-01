// V01: 未命名多返回结果槽（P0，covers L17/L18）。
// goret 根因族的其余形态（stress_batch8 v01）：多返回表达式逐个求值的途中发生 GC，
// 结果槽在首个 safepoint 前未写入。核心：
//   - mkNode(seed,id)：canary 节点；explodeWithGC(seed)：制造垃圾 + gcN 次 GC 后
//     返回确定性 int64——GC 恰好落在"多返回表达式逐个求值"的窗口内；
//   - 形态 A：(*node,int64,*node)——中间表达式含 GC：第一/第三个返回值在
//     explodeWithGC 完成前未写入结果槽（首值只挂在求值临时槽上，必须跨 GC 存活）；
//   - 形态 B：(int64,Big,*node) Big 264B——GC 在第一个表达式内：Big/*node 结果槽
//     在整个 explodeWithGC 期间未写；
//   - 形态 C：(Big,Big2,error)——GC 在 Big2 构造表达式内（先构造 → GC → 返回）：
//     Big2 临时槽跨 GC + Big/error 结果槽在 GC 期间未写；
//   - 形态 D：(any,[]*node,string)——接口/切片/字符串三槽：装箱指针、切片底数组、
//     字符串头在 GC 期间均未落槽；
//   - 形态 E：嵌套 return combineE(explodeWithGC(...), mkNode(...))——多层结果槽
//     （内层 combineE 与外层 fE2 的结果槽在 GC 期间都未写）；
//   - 每轮 gcChurn 并行；调用方在调用后立即 gcGate() 再分字段校验 canary；
//     window profile（STW+checkmark）为放大器。
//
// 官方 Go 恒 PASS；崩溃（found bad pointer in Go heap / pointer to free
// object / marked free object）= 编译器 bug（未命名结果槽未入口清零/栈图漏标）；
// FAIL canary/零值 = 确定性 UAF（脏槽被当活指针扫描或槽未清零泄漏脏值）。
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
	"weak"
)

const (
	scenario = "v01_unnamed_multiret_slots"

	bigPtrs  = 16
	bigWords = 8
	bigPad   = 7 // Big = 128+64+8+8+56 = 264B（33 words；17 个指针字段）

	big2Ptrs  = 8
	big2Words = 4
	big2Pad   = 4 // Big2 = 64+32+8+8+32 = 144B（18 words；9 个指针字段）

	sliceN = 3

	gcN = 3 // explodeWithGC 内部显式 GC 次数

	roundStride = 50_000

	offA = 0
	offB = 10_000
	offC = 20_000
	offD = 30_000
	offE = 40_000
	offW = 60_000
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

// Big2：144B，9 个指针字段。
type Big2 struct {
	Ptrs  [big2Ptrs]*node
	Words [big2Words]uint64
	Tail  *node
	Seq   int64
	Pad   [big2Pad]uint64
}

// vErr：错误结果 canary。
type vErr struct {
	code int64
	seed uint64
}

func (e vErr) Error() string { return fmt.Sprintf("v01 err code=%d seed=%d", e.code, e.seed) }

func mkErr(seed uint64, base int64) error {
	return vErr{code: base + 9999, seed: seed}
}

var (
	gBeats    int64
	gChecks   int64
	gGates    int64
	gGcChurn  int64
	gWeak     int64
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

func wordPattern(seed uint64, base int64, i int) uint64 {
	return seed*0x9E3779B97F4A7C15 + uint64(base)*uint64(i+1)*0x2545F4914F6CDD1D + uint64(i)*0x5EED5EED
}

// explodeVal：explodeWithGC 的确定性返回值。
func explodeVal(seed uint64) int64 {
	return int64(seed*0x9E3779B97F4A7C15 ^ 0x2545F4914F6CDD1D)
}

// explodeWithGC：制造垃圾 + gcN 次 GC 后返回。GC 恰好发生在多返回表达式
// 逐个求值的途中——此刻调用方的结果槽尚未写入（v01 的核心扫描窗口）。
//
//go:noinline
func explodeWithGC(seed uint64) int64 {
	garbage := make([][]byte, 0, 64)
	for i := 0; i < 64; i++ {
		buf := make([]byte, 256+int(seed%64))
		buf[0] = byte(i)
		garbage = append(garbage, buf)
	}
	for i := 0; i < gcN; i++ {
		runtime.GC()
	}
	runtime.KeepAlive(garbage)
	return explodeVal(seed)
}

// explodeBig2：先构造 Big2 再 GC 再返回——Big2 临时槽必须跨 GC 存活，
// 且调用方（fC）的 Big/error 结果槽在整个 GC 期间未写。
//
//go:noinline
func explodeBig2(seed uint64, base int64) Big2 {
	b := makeBig2(seed, base)
	for i := 0; i < gcN; i++ {
		runtime.GC()
	}
	return b
}

// explodeSlice：构造切片 → GC → 返回——切片底数组必须跨 GC 存活，
// fD 的 string 结果槽在 GC 期间未写。
//
//go:noinline
func explodeSlice(seed uint64, base int64) []*node {
	sl := make([]*node, sliceN)
	for i := range sl {
		sl[i] = mkNode(seed, base+1000+int64(i))
	}
	for i := 0; i < gcN; i++ {
		runtime.GC()
	}
	return sl
}

func mkStr(seed uint64, base int64) string {
	return fmt.Sprintf("v01.%d.%d", seed, base)
}

// ---------------------------------------------------------------- 五个形态

// 形态 A：(*node, int64, *node)。中间表达式含 GC：第一/第三个返回值在
// explodeWithGC 完成前未写入结果槽；首值仅存于求值临时槽（跨 GC 存活断言）。
//
//go:noinline
func fA(seed uint64, base int64) (*node, int64, *node) {
	return mkNode(seed, base), explodeWithGC(seed), mkNode(seed, base+1)
}

// 形态 B：(int64, Big, *node)。GC 在第一个表达式内：Big/*node 结果槽在
// 整个 explodeWithGC 期间未写。
//
//go:noinline
func fB(seed uint64, base int64) (int64, Big, *node) {
	return explodeWithGC(seed), makeBig(seed, base), mkNode(seed, base+bigPtrs+1)
}

// 形态 C：(Big, Big2, error)。GC 在中间表达式（Big2 构造）内：Big 临时槽
// 与 Big2 临时槽跨 GC，error 结果槽在 GC 期间未写。
//
//go:noinline
func fC(seed uint64, base int64) (Big, Big2, error) {
	return makeBig(seed, base), explodeBig2(seed, base), mkErr(seed, base)
}

// 形态 D：(any, []*node, string)。接口/切片/字符串三槽：装箱指针、切片底数组、
// 字符串头在 GC 期间均未落槽（切片临时槽跨 GC）。
//
//go:noinline
func fD(seed uint64, base int64) (any, []*node, string) {
	return any(mkNode(seed, base)), explodeSlice(seed, base), mkStr(seed, base)
}

// 形态 E1：(int64, *node)。GC 在第一个表达式内：*node 结果槽在 GC 期间未写。
//
//go:noinline
func fE1(seed uint64, base int64) (int64, *node) {
	return explodeWithGC(seed), mkNode(seed, base+2)
}

// combineE：中间汇合函数——其自身返回槽在其参数求值（含 GC）期间未写。
//
//go:noinline
func combineE(n int64, p *node, base int64) (int64, *node) {
	return n + base, p
}

// 形态 E2：表达式嵌套 return f(explodeWithGC(...), mkNode(...))——explodeWithGC
// 先求值（GC 期间 combineE 与 fE2 的结果槽全部未写），mkNode 结果与标量经
// combineE 再落入 fE2 的结果槽（多层结果槽）。
//
//go:noinline
func fE2(seed uint64, base int64) (int64, *node) {
	return combineE(explodeWithGC(seed), mkNode(seed, base+2), base)
}

// ---------------------------------------------------------------- 构造与校验

//go:noinline
func makeBig(seed uint64, base int64) Big {
	var b Big
	for i := range b.Ptrs {
		b.Ptrs[i] = mkNode(seed, base+int64(i))
	}
	b.Tail = mkNode(seed, base+bigPtrs)
	for i := range b.Words {
		b.Words[i] = wordPattern(seed, base, i)
	}
	for i := range b.Pad {
		b.Pad[i] = uint64(base)*0x9E37 + uint64(i) + 1
	}
	b.Seq = base
	return b
}

//go:noinline
func makeBig2(seed uint64, base int64) Big2 {
	var b Big2
	for i := range b.Ptrs {
		b.Ptrs[i] = mkNode(seed, base+int64(i))
	}
	b.Tail = mkNode(seed, base+big2Ptrs)
	for i := range b.Words {
		b.Words[i] = wordPattern(seed, base, 100+i)
	}
	for i := range b.Pad {
		b.Pad[i] = uint64(base)*0x9E37 + uint64(i) + 1
	}
	b.Seq = base
	return b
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

//go:noinline
func checkBig(b Big, seed uint64, base int64, phase string) {
	for i := range b.Ptrs {
		checkNode(b.Ptrs[i], seed, base+int64(i), phase+".P")
	}
	checkNode(b.Tail, seed, base+bigPtrs, phase+".Tail")
	for i := range b.Words {
		if b.Words[i] != wordPattern(seed, base, i) {
			failf("phase=%s: Words[%d]=%#x want=%#x", phase, i, b.Words[i], wordPattern(seed, base, i))
		}
	}
	for i := range b.Pad {
		if b.Pad[i] != uint64(base)*0x9E37+uint64(i)+1 {
			failf("phase=%s: Pad[%d]=%#x want=%#x", phase, i, b.Pad[i], uint64(base)*0x9E37+uint64(i)+1)
		}
	}
	if b.Seq != base {
		failf("phase=%s: Seq=%d want=%d", phase, b.Seq, base)
	}
	runtime.KeepAlive(&b)
}

//go:noinline
func checkBig2(b Big2, seed uint64, base int64, phase string) {
	for i := range b.Ptrs {
		checkNode(b.Ptrs[i], seed, base+int64(i), phase+".P")
	}
	checkNode(b.Tail, seed, base+big2Ptrs, phase+".Tail")
	for i := range b.Words {
		if b.Words[i] != wordPattern(seed, base, 100+i) {
			failf("phase=%s: Words[%d]=%#x want=%#x", phase, i, b.Words[i], wordPattern(seed, base, 100+i))
		}
	}
	if b.Seq != base {
		failf("phase=%s: Seq=%d want=%d", phase, b.Seq, base)
	}
	runtime.KeepAlive(&b)
}

//go:noinline
func checkErr(e error, seed uint64, base int64, phase string) {
	ve, ok := e.(vErr)
	if !ok {
		failf("phase=%s: err 类型=%T want=vErr", phase, e)
	}
	if ve.code != base+9999 || ve.seed != seed {
		failf("phase=%s: err canary code=%d seed=%d want=%d/%d", phase, ve.code, ve.seed, base+9999, seed)
	}
}

//go:noinline
func checkAny(v any, seed uint64, wantID int64, phase string) {
	n, ok := v.(*node)
	if !ok {
		failf("phase=%s: 接口断言失败 type=%T want=*node", phase, v)
	}
	checkNode(n, seed, wantID, phase)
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

	// A：(*node, int64, *node)——调用后立即 GC 再校验两个指针 + 标量。
	p1, n, p2 := fA(w.seed, base+offA)
	gcGate()
	checkNode(p1, w.seed, base+offA, "v01.A.p1")
	if n != explodeVal(w.seed) {
		failf("phase=v01.A: n=%#x want=%#x", n, explodeVal(w.seed))
	}
	checkNode(p2, w.seed, base+offA+1, "v01.A.p2")

	// B：(int64, Big, *node)——调用后立即 GC 再校验 Big 全字段 + 指针。
	n, b, p := fB(w.seed, base+offB)
	gcGate()
	if n != explodeVal(w.seed) {
		failf("phase=v01.B: n=%#x want=%#x", n, explodeVal(w.seed))
	}
	checkBig(b, w.seed, base+offB, "v01.B.big")
	checkNode(p, w.seed, base+offB+bigPtrs+1, "v01.B.p")

	// C：(Big, Big2, error)——调用后立即 GC 再校验。
	b, b2, e := fC(w.seed, base+offC)
	gcGate()
	checkBig(b, w.seed, base+offC, "v01.C.big")
	checkBig2(b2, w.seed, base+offC, "v01.C.big2")
	checkErr(e, w.seed, base+offC, "v01.C.err")

	// D：(any, []*node, string)——接口断言、切片内容、字符串内容。
	v, sl, s := fD(w.seed, base+offD)
	gcGate()
	checkAny(v, w.seed, base+offD, "v01.D.any")
	if len(sl) != sliceN {
		failf("phase=v01.D: sl len=%d want=%d", len(sl), sliceN)
	}
	for i := range sl {
		checkNode(sl[i], w.seed, base+offD+1000+int64(i), "v01.D.sl")
	}
	if s != mkStr(w.seed, base+offD) {
		failf("phase=v01.D: s=%q want=%q", s, mkStr(w.seed, base+offD))
	}

	// E：嵌套/多层结果槽。
	n, p = fE1(w.seed, base+offE)
	gcGate()
	if n != explodeVal(w.seed) {
		failf("phase=v01.E1: n=%#x want=%#x", n, explodeVal(w.seed))
	}
	checkNode(p, w.seed, base+offE+2, "v01.E1.p")

	n, p = fE2(w.seed, base+offE+100)
	gcGate()
	if n != explodeVal(w.seed)+base+offE+100 {
		failf("phase=v01.E2: n=%#x want=%#x", n, explodeVal(w.seed)+base+offE+100)
	}
	checkNode(p, w.seed, base+offE+102, "v01.E2.p")

	// weak 强引用断言：结果仍被强引用时对象不得被回收（结果槽漏标探针）。
	probe := makeBig(w.seed, base+offW)
	wp := weak.Make(probe.Ptrs[0])
	gcGate()
	pv := wp.Value()
	if pv == nil {
		failf("phase=v01.weak worker=%d round=%d: 结果仍被强引用却已回收（结果槽漏标）", w.id, r)
	}
	checkNode(pv, w.seed, base+offW, "v01.weak")
	atomic.AddInt64(&gWeak, 1)
	checkBig(probe, w.seed, base+offW, "v01.weak.full")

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
	if sz := reflect.TypeOf(Big2{}).Size(); sz < 128 {
		failf("phase=preflight: Big2 size=%d want >=128", sz)
	}

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds big_size=%d big2_size=%d gc_n=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0),
		seed, seconds, workers, fixed, hb, reflect.TypeOf(Big{}).Size(), reflect.TypeOf(Big2{}).Size(), gcN)
	fmt.Printf("scenario=%s phase=preflight note=unnamed_multiret_slots; forms=(*node,int64,*node),(int64,Big,*node),(Big,Big2,error),(any,[]*node,string),nested\n", scenario)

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
	if want := rounds; atomic.LoadInt64(&gWeak) != want {
		failf("phase=final: weak 探针=%d want=%d", atomic.LoadInt64(&gWeak), want)
	}

	runtime.GC()
	runtime.GC()
	ng := waitBaseline(baseGoroutines, 6, 5*time.Second)
	if ng > baseGoroutines+4 {
		failf("phase=final: goroutines baseline=%d after=%d: goroutine 泄漏", baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d canary_checks=%d gates=%d gc_churn=%d weak=%d num_gc=%d heap_alloc=%d heap_objects=%d goroutines_start=%d goroutines_final=%d\n",
		rounds, atomic.LoadInt64(&gChecks), atomic.LoadInt64(&gGates),
		atomic.LoadInt64(&gGcChurn), atomic.LoadInt64(&gWeak),
		m.NumGC, m.HeapAlloc, m.HeapObjects, baseGoroutines, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
