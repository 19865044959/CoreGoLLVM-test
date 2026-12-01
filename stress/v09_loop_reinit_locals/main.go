// V09: 循环重初始化局部（P0，covers L17/L11）。
// batch8 v09 条目：循环体每轮重新声明的局部（[16]*node 数组、interface、slice、
// string、264B struct），循环体顶部先 GC 再赋值。零化点必须每轮（或循环前）且
// 支配循环内全部 safepoint：复用后未零化 → 未赋值槽残留上轮旧值/悬挂 →
// nil 校验失配；已写槽不标活 → 对象被提前回收 → canary 失配；携带槽
// （跨迭代活越）若被误零化 → 循环外读到零值/失效 → canary 失配；携带槽在
// 窗口 GC 时仍持上轮已死指针，被误标活 → 扫到悬挂 → 崩溃。
//
// 变体：
//   - 单循环（loopBody）：每轮部分赋值（(j+i)%3 模式——未赋值槽与上一轮互补，
//     复用后未零化必然露馅）；条件跳过赋值（iface 每 4 轮跳过、Big 每 5 轮
//     跳过——跳过轮保持零）；携带槽（carried 数组/接口）跨迭代活越，循环外
//     使用最后一轮的值（零化点不得早于循环）；
//   - 双循环嵌套（nestedBody）：内层声明局部，外层 GC 在内层循环外——
//     zero-point 支配层级（外层局部跨内层循环活越、内层局部在外层 GC 处已死）。
//
// 官方 Go 恒 PASS；崩溃 = 编译器 bug（循环 zero-point 错位/栈图漏标）；
// FAIL 零值/canary = 确定性错误（复用后未零化/提前回收）。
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
	scenario = "v09_loop_reinit_locals"

	arrN     = 16  // [16]*node 局部数组
	loopN    = 16  // 单循环/内层循环迭代数
	outerN   = 6   // 双循环外层迭代数
	bigPtrs  = 8   // Big：8 指针 + 8 字 + 16 pad + tail = 264B
	bigWords = 8
	bigPad   = 16

	fixedRoundsDefault = 100
)

// node：探针对象。canary 由 (seed,id) 决定，任何回收/复用/脏值扫描都会失配。
type node struct {
	id  int64
	v   int64
	pad [2]uint64
}

// Big：264B（指针/非指针混合），循环内每轮重新声明的大 struct 槽。
// 布局：Ptrs 0..64（位图 word0）、Words 64..128（非指针）、Pad 128..256（非指针）、
// Tail 256（位图 word0 末字节）。
type Big struct {
	Ptrs  [bigPtrs]*node
	Words [bigWords]uint64
	Pad   [bigPad]uint64
	Tail  *node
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

func wordPattern(seed uint64, base int64, i int) uint64 {
	return seed*0x9E3779B97F4A7C15 + uint64(base)*uint64(i+1)*0x2545F4914F6CDD1D + uint64(i)*0x5EED5EED
}

// makeBig：构造 264B 大 struct（按值返回，返回槽 + 调用方局部槽双路径）。
//
//go:noinline
func makeBig(seed uint64, base int64) Big {
	var b Big
	for i := range b.Ptrs {
		b.Ptrs[i] = newNode(seed, base+int64(i))
	}
	b.Tail = newNode(seed, base+bigPtrs)
	for i := range b.Words {
		b.Words[i] = wordPattern(seed, base, i)
	}
	for i := range b.Pad {
		b.Pad[i] = uint64(base)*0x9E37 + uint64(i) + 1
	}
	return b
}

var (
	gBeats      int64
	gGates      int64
	gChurn      int64
	gShapes     int64
	gNodeChecks int64
	gStarted    int64
	gFinished   int64
	gSeed       uint64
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

// gcHelper：noinline helper 承载 GC——调用点的 caller 帧 liveness/栈图是被测
// 对象（扫描窗口精确落在 helper 调用点）。
//
//go:noinline
func gcHelper() {
	runtime.GC()
	atomic.AddInt64(&gGates, 1)
}

//go:noinline
func checkNode(n *node, seed uint64, wantID int64, phase string) {
	if n == nil {
		failf("phase=%s: nil *node want id=%d（局部槽漏标/UAF）", phase, wantID)
	}
	if n.id != wantID || n.v != nodeMagic(seed, n.id) {
		failf("phase=%s: canary mismatch id=%d want=%d v=%#x want=%#x（UAF/复用）",
			phase, n.id, wantID, n.v, nodeMagic(seed, wantID))
	}
	atomic.AddInt64(&gNodeChecks, 1)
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
	if b.Pad[0] != uint64(base)*0x9E37+1 || b.Pad[bigPad-1] != uint64(base)*0x9E37+uint64(bigPad) {
		failf("phase=%s: Pad corrupted [%#x %#x]", phase, b.Pad[0], b.Pad[bigPad-1])
	}
}

// checkBigZero：跳过轮未赋值的 Big 槽必须保持零值（指针全 nil）。
//
//go:noinline
func checkBigZero(b Big, phase string) {
	for i := range b.Ptrs {
		if b.Ptrs[i] != nil {
			failf("phase=%s: Ptrs[%d] 非零（跳过轮未零化/脏值扫描）", phase, i)
		}
	}
	if b.Tail != nil {
		failf("phase=%s: Tail 非零（跳过轮未零化）", phase)
	}
}

// ---------- 单循环 ----------

// loopBody：循环体顶部先 GC 再赋值；每轮重新声明的局部（[16]*node 数组、
// interface、slice、string、264B struct）；携带槽跨迭代活越到循环外。
//
//go:noinline
func loopBody(seed uint64, base int64) int64 {
	var sum int64
	var carried [arrN]*node
	var carriedIface any
	for i := 0; i < loopN; i++ {
		gcHelper() // 顶部 GC：本轮槽尚未零化/赋值（上轮值已死——栈图不得标活）

		// 每轮重新声明：声明即零化（zero-point 必须支配本循环体全部 safepoint）。
		arr := [arrN]*node{}
		iface := any(nil)
		sl := []*node(nil)
		str := ""

		// 部分赋值：元素 j 当 (j+i)%3 != 0 才赋值——未赋值槽必须保持零。未赋值
		// 集合与上一轮互补（上轮已赋值槽本轮未赋值）→ 复用后未零化必然露馅。
		for j := 0; j < arrN; j++ {
			if (j+i)%3 != 0 {
				arr[j] = newNode(seed, base+int64(i)*100+int64(j))
			}
		}
		// 条件跳过赋值：i%4==1 轮 iface 保持零。
		if i%4 != 1 {
			iface = any(newNode(seed, base+int64(i)*100+40))
		}
		sl = []*node{newNode(seed, base+int64(i)*100+50), newNode(seed, base+int64(i)*100+51), newNode(seed, base+int64(i)*100+52)}
		str = "iter-" + strconv.Itoa(i)

		// Big：i%5==2 轮保持零（条件跳过）。
		var big Big
		if i%5 != 2 {
			big = makeBig(seed, base+int64(i)*1000)
		}

		gcHelper() // 赋值后 GC：已写槽必须标活、未写槽必须为零可扫

		for j := 0; j < arrN; j++ {
			if (j+i)%3 != 0 {
				checkNode(arr[j], seed, base+int64(i)*100+int64(j), "v09.loop.arr")
				sum += arr[j].v
			} else if arr[j] != nil {
				failf("phase=v09.loop: arr[%d] iter=%d 未赋值槽非零（复用后未零化）", j, i)
			}
		}
		if i%4 == 1 {
			if iface != nil {
				failf("phase=v09.loop: iface iter=%d 跳过轮未保持零", i)
			}
		} else {
			n, ok := iface.(*node)
			if !ok || n == nil {
				failf("phase=v09.loop: iface iter=%d 损坏（%T）", i, iface)
			}
			checkNode(n, seed, base+int64(i)*100+40, "v09.loop.iface")
		}
		if len(sl) != 3 {
			failf("phase=v09.loop: sl len=%d want=3", len(sl))
		}
		for k, p := range sl {
			checkNode(p, seed, base+int64(i)*100+50+int64(k), "v09.loop.sl")
		}
		if str != "iter-"+strconv.Itoa(i) {
			failf("phase=v09.loop: str=%q iter=%d 损坏", str, i)
		}
		if i%5 == 2 {
			checkBigZero(big, "v09.loop.big")
		} else {
			checkBig(big, seed, base+int64(i)*1000, "v09.loop.big")
		}

		// 携带槽：每轮赋值（跨迭代活越）。
		carried = arr
		carriedIface = iface

		gcHelper() // 轮尾 GC
	}

	// 循环外使用最后一轮的值：携带槽活越到循环外——零化点不得早于循环
	// （误零化会在循环外读到零值/回收对象）。
	gcHelper()
	last := loopN - 1
	checkNode(carried[1], seed, base+int64(last)*100+1, "v09.carried.arr1")
	cn, ok := carriedIface.(*node)
	if !ok || cn == nil || cn.id != base+int64(last)*100+40 {
		failf("phase=v09.carried: last iface=%v（%T）want id=%d（零化点早于循环）",
			carriedIface, carriedIface, base+int64(last)*100+40)
	}
	checkNode(cn, seed, base+int64(last)*100+40, "v09.carried.iface")
	sum += carried[1].v
	atomic.AddInt64(&gShapes, 1)
	return sum
}

// ---------- 双循环嵌套 ----------

// nestedBody：双循环嵌套（内层声明局部，外层 GC 在内层循环外）——zero-point
// 支配层级：内层零化点支配内层 GC；外层局部跨内层循环活越（内层顶部/底部 GC
// 必须标活），内层局部在外层 GC（内层循环外）处已死（不得标活）。
//
//go:noinline
func nestedBody(seed uint64, base int64) int64 {
	var sum int64
	var outerArr [arrN]*node
	var outerIface any
	for o := 0; o < outerN; o++ {
		outerArr[0] = newNode(seed, base+int64(o)*10_000)
		outerArr[arrN-1] = newNode(seed, base+int64(o)*10_000+arrN-1)
		outerIface = any(outerArr[0])

		for i := 0; i < loopN; i++ {
			gcHelper() // 内层顶部 GC：外层槽（已写）必须标活；内层槽未零化

			innerArr := [arrN]*node{}
			innerIface := any(nil)
			var innerBig Big

			for j := 0; j < arrN; j++ {
				if (j+i+o)%3 != 0 {
					innerArr[j] = newNode(seed, base+int64(o)*10_000+int64(i)*100+int64(j))
				}
			}
			innerIface = any(newNode(seed, base+int64(o)*10_000+int64(i)*100+40))
			if i%3 == 0 {
				innerBig = makeBig(seed, base+int64(o)*10_000+int64(i)*1000)
			}

			gcHelper() // 内层 GC：内层槽已写必须标活；外层槽仍活

			for j := 0; j < arrN; j++ {
				if (j+i+o)%3 != 0 {
					checkNode(innerArr[j], seed, base+int64(o)*10_000+int64(i)*100+int64(j), "v09.nested.innerArr")
					sum += innerArr[j].v
				} else if innerArr[j] != nil {
					failf("phase=v09.nested: innerArr[%d] o=%d i=%d 未赋值槽非零", j, o, i)
				}
			}
			n, ok := innerIface.(*node)
			if !ok || n == nil {
				failf("phase=v09.nested: innerIface o=%d i=%d 损坏（%T）", o, i, innerIface)
			}
			checkNode(n, seed, base+int64(o)*10_000+int64(i)*100+40, "v09.nested.innerIface")
			if i%3 == 0 {
				checkBig(innerBig, seed, base+int64(o)*10_000+int64(i)*1000, "v09.nested.big")
			} else {
				checkBigZero(innerBig, "v09.nested.big")
			}

			gcHelper() // 内层底部 GC：外层槽跨内层迭代仍活
			checkNode(outerArr[0], seed, base+int64(o)*10_000, "v09.nested.outer0")
		}

		// 外层 GC 在内层循环外：内层局部槽已死（不得标活），外层槽活（必须标活）。
		gcHelper()
		checkNode(outerArr[0], seed, base+int64(o)*10_000, "v09.nested.outer0.post")
		checkNode(outerArr[arrN-1], seed, base+int64(o)*10_000+arrN-1, "v09.nested.outerN.post")
		if n, ok := outerIface.(*node); !ok || n == nil || n.id != base+int64(o)*10_000 {
			failf("phase=v09.nested: outerIface o=%d 损坏", o)
		}
		sum += outerArr[0].v
	}
	atomic.AddInt64(&gShapes, 1)
	return sum
}

// ---------- worker ----------

type worker struct {
	id     int64
	seed   uint64
	base0  int64
	rounds int64
}

//go:noinline
func (w *worker) round(r int64) {
	base := w.base0 + r*1_000_000
	s1 := loopBody(w.seed, base)
	s2 := nestedBody(w.seed, base+200_000)
	_ = s1 + s2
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

// ---------- 通用 harness ----------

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
		atomic.AddInt64(&gChurn, 1)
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

func main() {
	setupCrashOutput()
	seconds := envInt("STRESS_SECONDS", 60, 0, 86400)
	workers := envInt("STRESS_WORKERS", 4, 1, 16)
	hb := envInt("STRESS_HEARTBEAT", 5, 1, 60)
	seed := envSeed(1)
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", fixedRoundsDefault, 1, 1000000))
	gSeed = seed

	if sz := reflect.TypeOf(Big{}).Size(); sz != 264 {
		failf("phase=preflight: Big size=%d want=264（探针结构退化）", sz)
	}
	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds loop_n=%d outer_n=%d big_size=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0),
		seed, seconds, workers, fixed, hb, loopN, outerN, reflect.TypeOf(Big{}).Size())
	fmt.Printf("scenario=%s phase=preflight note=loop_reinit_locals; variants=partial_assign,cond_skip,carried_cross_iter,nested_zero_dominance\n", scenario)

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
	if want := rounds * 2; atomic.LoadInt64(&gShapes) != want {
		failf("phase=final: 形态计数=%d want=%d", atomic.LoadInt64(&gShapes), want)
	}
	if atomic.LoadInt64(&gNodeChecks) == 0 {
		failf("phase=final: 没有执行 canary 校验")
	}

	runtime.GC()
	runtime.GC()
	ng := waitBaseline(baseGoroutines, 6, 5*time.Second)
	if ng > baseGoroutines+4 {
		failf("phase=final: goroutines baseline=%d after=%d: goroutine 泄漏", baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d shapes=%d canary_checks=%d gates=%d gc_churn=%d num_gc=%d heap_alloc=%d heap_objects=%d goroutines_start=%d goroutines_final=%d\n",
		rounds, atomic.LoadInt64(&gShapes), atomic.LoadInt64(&gNodeChecks),
		atomic.LoadInt64(&gGates), atomic.LoadInt64(&gChurn),
		m.NumGC, m.HeapAlloc, m.HeapObjects, baseGoroutines, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
