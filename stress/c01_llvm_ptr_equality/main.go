// C01: LLVM 层栈槽合并 × 指针相等一致性（P0，covers L17/L11）。
//
// LLVM#45725/#57725 迁移：两个生命周期不重叠的 alloca 地址被 icmp eq 比较且两地址
// 都逃逸时，StackColoring 槽合并后二者同址，但优化仍把比较判为 false——"相等指针
// 比较不相等"（rust#107975 用 LLVM 15.0.7 复现，= CoreGoLLVM 基线 LLVM 15.x）。
//
// 合法断言面（官方 Go 必全绿）：
//   - 同帧同时存活的两个栈对象地址必不等（编译器必须给不同槽）；
//   - 内容校验经真实指针（编译器在 copystack 中重定位）；uintptr 只做同帧
//     数值比较，**不做**"GC 后经 uintptr 解引用"（规范 UB，b02 原版教训）；
//   - 递归 + 条件分支声明同尺寸局部的地址矩阵（#57725 形态）。
// CoreGo 上若 lifetime 提前结束/槽错并 → 同址断言 FAIL 或内容被覆盖 → 命中。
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
	"unsafe"
)

const scenario = "c01_llvm_ptr_equality"

const (
	nA = 32 // 同帧比较对数组尺寸
	nB = 64 // 逃逸记录数组尺寸

	recCap = 2048
)

var (
	gSeed    uint64
	beats    int64
	started  int64
	finished int64
	gcCycles int64
)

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
		x = 0x5A5A5A5A5A5A5A5A
	}
	return int64(x)
}

func newNode(seed uint64, id int64) *node {
	return &node{id: id, v: nodeMagic(seed, id)}
}

// probeA / recordAddr：noinline callee 接收**真实指针参数**（调用点保活栈对象），
// 内部 GC + 记录帧内地址。返回的 uintptr 只在调用方做**数值比较**（同一帧的槽
// 在 copystack 中整体移动，相对位置不变 → 同址性比较有效）；内容校验一律经
// 真实指针（编译器在 copystack 中重定位）。注意：**uintptr 不参与 GC/栈移动的
// 重定位**，任何"GC 后经 uintptr 解引用"都是规范 UB（b02 原版教训），禁止。
//
//go:nocheckptr
//go:noinline
func probeA(buf *[nA]*node) uintptr {
	runtime.GC()
	atomic.AddInt64(&gcCycles, 1)
	return uintptr(unsafe.Pointer(buf))
}

//go:nocheckptr
//go:noinline
func recordAddr(buf *[nB]*node) uintptr {
	runtime.GC()
	atomic.AddInt64(&gcCycles, 1)
	return uintptr(unsafe.Pointer(buf))
}

// sameFrame：同一帧内两个同时存活的栈数组——官方 Go 上地址必不等。
// 若 LLVM 槽错并（a 的 lifetime 提前结束、与 b 合并）→ pa==pb → FAIL。
//
//go:nocheckptr
//go:noinline
func sameFrame(seed uint64, round int64) int64 {
	var checks int64
	var a [nA]*node
	baseA := round*100000 + 1000
	for j := 0; j < nA; j++ {
		a[j] = newNode(seed, baseA+int64(j))
	}
	pa := probeA(&a) // callee 内 GC + 记录地址
	var b [nA]*node
	baseB := round*100000 + 2000
	for j := 0; j < nA; j++ {
		b[j] = newNode(seed, baseB+int64(j))
	}
	pb := probeA(&b)
	// 同时存活：两个栈对象必须占不同槽 → 地址必不等（官方 Go 语义保证）。
	if pa == pb {
		failf("phase=sameFrame seed=%d round=%d: 同帧同时存活数组地址相等 pa==pb==%#x（槽错并，#45725）", seed, round, pa)
	}
	checks++
	for j := 0; j < nA; j += 4 {
		if a[j].v != nodeMagic(seed, baseA+int64(j)) {
			failf("phase=sameFrame/a seed=%d round=%d j=%d: canary 失配（a 被覆盖）", seed, round, j)
		}
		if b[j].v != nodeMagic(seed, baseB+int64(j)) {
			failf("phase=sameFrame/b seed=%d round=%d j=%d: canary 失配（b 被覆盖）", seed, round, j)
		}
	}
	checks++
	return checks
}

// recEntry：跨轮保留的 keep 根锚（真实指针，GC 保活）+ 期望 canary。地址断言
// 只在存活期做（sameFrame/escapePair 同帧比较）；跨轮一律经真实指针校验——
// 死栈槽的 uintptr 读回是规范 UB（槽可被合法复用），不作判据。
type recEntry struct {
	p    *node
	want int64
}

type recorder struct {
	entries  []recEntry
	added    int64
	verified int64
}

func (rec *recorder) add(p *node, want int64) {
	rec.added++
	if len(rec.entries) < recCap {
		rec.entries = append(rec.entries, recEntry{p: p, want: want})
	}
}

// verify 全量校验跨轮保留的 keep 根锚（对象被 GC 保活，内容 must 不变）。
func (rec *recorder) verify(phase string, round, wid int64) int64 {
	n := int64(len(rec.entries))
	for i := range rec.entries {
		e := &rec.entries[i]
		if e.p == nil {
			failf("phase=%s/rec seed=%d worker=%d round=%d entry=%d: keep 根锚为 nil（对象被回收）", phase, gSeed, wid, round, i)
		}
		if e.p.v != e.want {
			failf("phase=%s/rec seed=%d worker=%d round=%d entry=%d: keep canary 失配 got=%#x want=%#x（对象被提前回收/槽被覆写）",
				phase, gSeed, wid, round, i, e.p.v, e.want)
		}
	}
	rec.verified += n
	if n >= recCap {
		rec.entries = rec.entries[:0]
	}
	return n
}

// escapePair：连续两个局部各经 noinline callee 记录地址（callee 内 GC）——两对象
// 同帧并存，地址必不等（#132085 同面：lifetime-start-on-first-use 提前合并面）。
// keep 根锚保证对象在 GC 时刻可达；地址断言只在存活期做。
//
//go:nocheckptr
//go:noinline
func escapePair(seed uint64, round int64, rec *recorder) int64 {
	var checks int64
	var a [nB]*node
	baseA := round*100000 + 5000
	for j := 0; j < nB; j++ {
		a[j] = newNode(seed, baseA+int64(j))
	}
	keepA := a[0]
	ua := recordAddr(&a) // callee 内 GC + 记录地址
	checks++
	for j := 0; j < nB; j += 8 {
		if a[j].v != nodeMagic(seed, baseA+int64(j)) {
			failf("phase=escapePair/a seed=%d round=%d j=%d: canary 失配（#132085：lifetime 提前结束/合并）", seed, round, j)
		}
	}
	checks++
	var b [nB]*node
	baseB := round*100000 + 6000
	for j := 0; j < nB; j++ {
		b[j] = newNode(seed, baseB+int64(j))
	}
	keepB := b[0]
	ub := recordAddr(&b)
	checks++
	for j := 0; j < nB; j += 8 {
		if b[j].v != nodeMagic(seed, baseB+int64(j)) {
			failf("phase=escapePair/b seed=%d round=%d j=%d: canary 失配（#132085：lifetime 提前结束/合并）", seed, round, j)
		}
	}
	checks++
	// 两地址同帧并存时必不等（a、b 同时存活）。
	if ua == ub {
		failf("phase=escapePair/eq seed=%d round=%d: 同帧并存地址相等 ua==ub==%#x（槽错并）", seed, round, ua)
	}
	checks++
	// keep 根锚入环（跨轮校验用）。
	rec.add(keepA, nodeMagic(seed, baseA))
	rec.add(keepB, nodeMagic(seed, baseB))
	checks++
	return checks
}

// recTree：#57725 形态——递归 + 条件分支声明同尺寸局部；地址矩阵 + 本帧根跨递归。
//
//go:nocheckptr
//go:noinline
func recTree(seed uint64, depth int, round int64, rec *recorder) int64 {
	if depth <= 0 {
		return 0
	}
	var checks int64
	var keep *node
	var keepWant int64
	base := round*100000 + 8000 + int64(depth)*700
	if (round+int64(depth))&1 == 0 {
		var a [nA]*node
		for j := 0; j < nA; j++ {
			a[j] = newNode(seed, base+int64(j))
		}
		keep = a[0]
		keepWant = base
		var b [nA]*node
		for j := 0; j < nA; j++ {
			b[j] = newNode(seed, base+1000+int64(j))
		}
		if uintptr(unsafe.Pointer(&a[0])) == uintptr(unsafe.Pointer(&b[0])) {
			failf("phase=recTree seed=%d round=%d depth=%d: 分支双局部地址相等（#57725 槽错并）", seed, round, depth)
		}
		_ = probeA(&a)
		checks += 2
	} else {
		var b [nA]*node
		for j := 0; j < nA; j++ {
			b[j] = newNode(seed, base+2000+int64(j))
		}
		keep = b[0]
		keepWant = base + 2000
		var c [nA]*node
		for j := 0; j < nA; j++ {
			c[j] = newNode(seed, base+3000+int64(j))
		}
		if uintptr(unsafe.Pointer(&b[0])) == uintptr(unsafe.Pointer(&c[0])) {
			failf("phase=recTree seed=%d round=%d depth=%d: 分支双局部地址相等（#57725 槽错并）", seed, round, depth)
		}
		_ = probeA(&b)
		checks += 2
	}
	runtime.GC()
	atomic.AddInt64(&gcCycles, 1)
	checks += recTree(seed, depth-1, round, rec)
	if keep == nil || keep.v != nodeMagic(seed, keepWant) {
		failf("phase=recTree seed=%d round=%d depth=%d: 递归返回后本帧根失效（槽错并/栈扫描丢失）", seed, round, depth)
	}
	checks++
	return checks
}

type worker struct {
	id     int64
	seed   uint64
	rec    *recorder
	rounds int64
	checks int64
}

func (w *worker) round(r int64) {
	var c int64
	c += sameFrame(w.seed, r)
	c += escapePair(w.seed, r, w.rec)
	c += recTree(w.seed, 4, r, w.rec)
	c += w.rec.verify("round", r, w.id)
	w.checks += c
	w.rounds++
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
		atomic.AddInt64(&beats, 1)
		r++
	}
}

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

func gcChurn(stop <-chan struct{}, wg *sync.WaitGroup) {
	defer wg.Done()
	single := runtime.GOMAXPROCS(0) == 1
	var sink [][]byte
	for {
		select {
		case <-stop:
			return
		default:
		}
		for i := 0; i < 16; i++ {
			b := make([]byte, 4096)
			b[0] = byte(i)
			sink = append(sink, b)
		}
		for i := range sink {
			sink[i] = nil
		}
		sink = sink[:0]
		runtime.GC()
		atomic.AddInt64(&gcCycles, 1)
		if single {
			runtime.Gosched()
			time.Sleep(time.Millisecond)
		} else {
			time.Sleep(time.Millisecond)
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

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds nA=%d nB=%d rec_cap=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed, seconds, workers, fixed, hb, nA, nB, recCap)

	baseGoroutines := runtime.NumGoroutine()
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	ws := make([]*worker, workers)
	for i := 0; i < workers; i++ {
		ws[i] = &worker{
			id:   int64(i),
			seed: seed*1_000_003 + uint64(i+1)*7919,
			rec:  &recorder{},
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

	var roundsTotal, checksTotal, recVerified, recAdded int64
	for _, w := range ws {
		w.rec.verify("final", w.rounds, w.id)
		roundsTotal += w.rounds
		checksTotal += w.checks
		recVerified += w.rec.verified
		recAdded += w.rec.added
		if seconds == 0 && w.rounds != fixed {
			failf("phase=final seed=%d worker=%d: rounds=%d want=%d", seed, w.id, w.rounds, fixed)
		}
	}
	if s, f := atomic.LoadInt64(&started), atomic.LoadInt64(&finished); s != int64(workers) || f != s {
		failf("phase=final seed=%d: started=%d finished=%d workers=%d", seed, s, f, workers)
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
	fmt.Printf("metrics: rounds=%d canary_checks=%d rec_entries_verified=%d rec_entries_added=%d gc_in_scenario=%d num_gc=%d heap_alloc=%d heap_objects=%d goroutines=%d\n",
		roundsTotal, checksTotal, recVerified, recAdded, atomic.LoadInt64(&gcCycles), m.NumGC, m.HeapAlloc, m.HeapObjects, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
