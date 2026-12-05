// B06: defer 闭包读的 store 被优化消除（P0，covers [L17,L11]）。
//
// 根因（gofrontend afac7d7b，2017-12-27 "make sure variables captured by defer closure live"）：
// defer 闭包捕获的局部被后端认为只活在 try 块，`-O1/-O2` 下对捕获变量的 store 被当死代码
// 消除（例：didPanic=false 被删），finally（defer 执行）读到旧值/悬挂。gollvm/gccgo 前端
// 走同一 try/finally lowering——本场景复刻 didPanic 形状：
//
//   func f() { ok := true; defer func(){ if ok { ... } }(); ...多轮分配+GC... }
//
// 关键：ok 只被 defer 闭包读、普通路径不再读（否则后端不会删）——场景保证注册 defer 后
// 函数体（bodyChurn 分配+GC）与提前/正常 return 两路径都不触碰被探变量。
//
// 三种变体（每轮按 seed 轮换）：
//   0 多变量：ok(bool)/flag(int64)/phase(int64)/stub(*node) 各只在 defer 闭包读；
//   1 指针重赋值：p := canaryA → defer 闭包读 p（必须读到赋值后的 canaryB）→ p = canaryB；
//   2 循环内 defer（堆 defer 路径）+ 静态 defer（open-coded 路径）：loopK 在循环内三次
//     重赋值、tail 指针只被静态 defer 读；3 个循环闭包共享捕获变量，执行期必须读终值。
//
// 校验：defer 执行时按期望值判读（期望由 r/seed 独立重算）；提前 return 与正常 return
// 双路径；闭包执行数经本轮计数校验（提前 return 也必须执行全部 defer）；闭包内 checkNode
// 读指针存根/尾指针的 canary。
// 官方 Go 1.24.1 恒 PASS；CoreGoLLVM 上任何脏值/悬挂 = 命中。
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
	scenario = "b06_gccgo_defer_closure_store"

	varMulti  = 0 // 多变量：ok/flag/phase/stub 各只在 defer 闭包读
	varPtrRe  = 1 // 指针重赋值：闭包必须读到赋值后的 p
	varLoop   = 2 // 循环内 defer + 静态 defer（堆/open-coded 两路径）
	variantN  = 3

	youngN = 4

	tagYoung int64 = 1
	tagOld   int64 = 2
)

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
	seenPath    uint64 // 提前 return / 正常 return 覆盖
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

// bodyChurn：普通路径多轮分配 + GC。被探变量绝不在此被读；
// 返回值 = Σ sink[i][0] + r（确定性 36+r），GC 后内容校验。
//
//go:noinline
func bodyChurn(seed uint64, r int64) int64 {
	sink := make([][]byte, 0, 16)
	for i := 0; i < 8; i++ {
		b := make([]byte, 1024+int(r%5)*128)
		b[0] = byte(i + 1)
		sink = append(sink, b)
	}
	runtime.GC()
	sum := int64(0)
	for i := range sink {
		sum += int64(sink[i][0])
	}
	sink = nil
	runtime.GC()
	_ = seed
	return sum + r
}

// ---------- 变体 0：多变量（ok/flag/phase 标量 + stub 指针存根），各只在 defer 闭包读 ----------

//go:noinline
func deferStoreV0(w *worker, r int64, early bool, stub *node, cnt *int64) int64 {
	ok := true            // 复刻 didPanic 形状：此后普通路径不再读
	flag := int64(1000 + r%7)
	phase := int64(r%2 + 1)
	defer func() {
		// 闭包只读捕获变量；期望由 r/seed 独立重算（r 为参数，普通路径亦读）。
		if !ok {
			failf("scenario=%s phase=defer worker=%d round=%d seed=%d: ok=%v want=true (defer 闭包读到脏值：store 被消除)",
				scenario, w.id, r, w.seed, ok)
		}
		if flag != 1000+r%7 {
			failf("scenario=%s phase=defer worker=%d round=%d seed=%d: flag=%d want=%d (store 被消除)",
				scenario, w.id, r, w.seed, flag, 1000+r%7)
		}
		if phase != r%2+1 {
			failf("scenario=%s phase=defer worker=%d round=%d seed=%d: phase=%d want=%d (store 被消除)",
				scenario, w.id, r, w.seed, phase, r%2+1)
		}
		checkNode(w, stub, stub.id, tagYoung, "b06.v0.defer.stub")
		*cnt++
	}()

	checks := int64(0)
	if early {
		checks += bodyChurn(w.seed, r)
		return checks
	}
	checks += bodyChurn(w.seed, r)
	checks += bodyChurn(w.seed, r)
	return checks
}

// ---------- 变体 1：defer 闭包读指针局部 p；defer 前重赋值 p → 闭包必须读到赋值后的 p ----------

//go:noinline
func deferStoreV1(w *worker, r int64, early bool, canaryA, canaryB *node, cnt *int64) int64 {
	p := canaryA
	defer func() {
		// Go 语义：闭包按引用捕获 p → 执行期读当前值 = canaryB（赋值后）。
		// 若后端删掉 p = canaryB 的 store（普通路径不再读 p）→ 读到 canaryA → FAIL。
		checkNode(w, p, canaryB.id, tagYoung, "b06.v1.defer.p")
		*cnt++
	}()
	p = canaryB // 此后普通路径不再读 p —— 该 store 是死代码消除候选
	checks := int64(0)
	if early {
		checks += bodyChurn(w.seed, r)
		return checks
	}
	checks += bodyChurn(w.seed, r)
	checks += bodyChurn(w.seed, r)
	return checks
}

// ---------- 变体 2：循环内 defer（堆 defer 路径）+ 静态 defer（open-coded 路径） ----------

//go:noinline
func deferStoreV2(w *worker, r int64, early bool, tail *node, cnt *int64) int64 {
	defer func() { // 静态 defer：gc 工具链走 open-coded 路径；gccgo 走 __go_defer 栈记录
		checkNode(w, tail, tail.id, tagYoung, "b06.v2.defer.static.tail")
		*cnt++
	}()
	var loopK int64 // 捕获变量本体在循环外声明：闭包执行期必须读终值（三个闭包共享同一变量）
	for i := 0; i < 3; i++ {
		loopK = 7000 + r*10 + int64(i)
		defer func() { // 循环内 defer：堆 defer 路径（每条记录各带捕获）
			if loopK != 7000+r*10+2 {
				failf("scenario=%s phase=defer worker=%d round=%d seed=%d: loopK=%d want=%d (终值 store 被消除)",
					scenario, w.id, r, w.seed, loopK, 7000+r*10+2)
			}
			*cnt++
		}()
	}
	checks := int64(0)
	if early {
		checks += bodyChurn(w.seed, r)
		return checks
	}
	checks += bodyChurn(w.seed, r)
	checks += bodyChurn(w.seed, r)
	return checks
}

//go:noinline
func (w *worker) round(r int64) {
	youngBase := w.youngBase + r*4096
	young := make([]*node, youngN)
	for i := 0; i < youngN; i++ {
		id := youngBase + int64(i)
		young[i] = &node{id: id, v: nodeMagic(w.seed, id), tag: tagYoung}
	}

	variant := int((uint64(r) + w.seed) % variantN)
	early := r%2 == 0 // 提前 return / 正常 return 双路径随轮次交替
	w.seenVariant |= 1 << uint(variant)
	if early {
		w.seenPath |= 1
	} else {
		w.seenPath |= 2
	}

	var cnt int64 // 本轮 defer 闭包执行计数（同 goroutine 内读写，无需原子）
	var checks int64
	switch variant {
	case varMulti:
		checks += deferStoreV0(w, r, early, young[0], &cnt)
	case varPtrRe:
		checks += deferStoreV1(w, r, early, young[1], young[2], &cnt)
	case varLoop:
		checks += deferStoreV2(w, r, early, young[3], &cnt)
	}
	wantExec := int64(1)
	if variant == varLoop {
		wantExec = 4 // 3 循环 defer + 1 静态 defer（LIFO 依次执行）
	}
	if cnt != wantExec {
		failf("scenario=%s phase=post-call worker=%d round=%d seed=%d variant=%d: defer 闭包执行数=%d want=%d (defer 未全部执行)",
			scenario, w.id, r, w.seed, variant, cnt, wantExec)
	}

	// 被探指针存根/尾指针跨 GC 后仍完好（含 bodyChurn 内 GC 与下面这次显式 GC）。
	for i := 0; i < youngN; i++ {
		checkNode(w, young[i], youngBase+int64(i), tagYoung, "b06.post-round")
	}
	w.checks += checks + youngN + cnt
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

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds variants=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0),
		seed, seconds, workers, fixed, hb, variantN)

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
		// 固定轮数 >= 2：提前/正常 return 双路径必须都走过；>= 3：3 变体全覆盖。
		if seconds == 0 && fixed >= 2 && w.seenPath != 0b11 {
			failf("scenario=%s phase=final seed=%d worker=%d: return-path coverage=%#x want=0b11 (提前/正常 return 未全覆盖)", scenario, seed, w.id, w.seenPath)
		}
		if seconds == 0 && fixed >= 3 && w.seenVariant != 0b111 {
			failf("scenario=%s phase=final seed=%d worker=%d: variant coverage=%#x want=0b111 (变体未全覆盖)", scenario, seed, w.id, w.seenVariant)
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
