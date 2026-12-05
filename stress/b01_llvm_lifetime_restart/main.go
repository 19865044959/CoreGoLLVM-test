// B01: LLVM 层同块 lifetime 重启槽错并（P0，covers L17/L11）。
//
// 目标：让 gollvm（LLVM 15.x 后端）的 StackColoring/lifetime 标记在「同一 alloca
// 块内 lifetime.end→start 二次重启」处现形（PR15707 / LLVM#57725）：若只认第一次
// start，仍活或即将重启的槽会与另一同尺寸槽错并 → 第一段逃逸出去的指针读到新
// 对象/被覆盖成 nil → canary 失配。官方 Go 为合法程序，必须全绿。
//
// 形态：
//   - f64/f256/f1024：三种帧尺寸（64/256/1024，按 seed 轮换）的循环内局部数组，
//     每轮填充 canary → noinline recorder(&buf)（内部 GC + 把 buf[0] 存进跨轮保留
//     环并返回）→ 全量校验 → 下一轮（同一 alloca 槽 lifetime 结束又重启）；
//   - altLoop：同函数内 buf/buf2 两个同尺寸数组隔轮交替（错并候选对）；
//   - twoSeg：`{var a; use(a)}; {var b; use(b)}` 兄弟作用域，第一段逃逸指针跨
//     第二段与两轮 GC 后仍须有效；
//   - recTree：#57725 形态——递归 + 条件分支声明同尺寸局部 + 本帧根跨递归校验；
//   - depthJitter：循环内嵌套递归调用，按轮改变每轮帧深。
//
// 校验：每轮全量 canary；recorder 环里的旧轮指针在后续任意轮 GC 后仍指向原对象
// （值正确）；任何失配/崩溃即命中。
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

const scenario = "b01_llvm_lifetime_restart"

const (
	n64   = 64
	n256  = 256
	n1024 = 1024

	recCap = 1024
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

// recEntry：跨轮保留的旧帧指针 + 期望 canary。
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

// verify 全量校验跨轮保留的旧帧指针；满额后清空续记。
func (rec *recorder) verify(phase string, round, wid int64) int64 {
	n := int64(len(rec.entries))
	for i := range rec.entries {
		e := &rec.entries[i]
		if e.p == nil {
			failf("phase=%s/rec seed=%d worker=%d round=%d entry=%d: 旧轮记录指针为 nil（槽被覆盖成 nil）", phase, gSeed, wid, round, i)
		}
		if e.p.v != e.want {
			failf("phase=%s/rec seed=%d worker=%d round=%d entry=%d: 旧轮记录指针 canary 失配 got=%#x want=%#x（槽被覆盖成新对象/对象被提前回收）",
				phase, gSeed, wid, round, i, e.p.v, e.want)
		}
	}
	rec.verified += n
	if n >= recCap {
		rec.entries = rec.entries[:0]
	}
	return n
}

// recorder64/256/1024：noinline GC 边界 + 逃逸点。buf 是这些节点在 GC 时刻的
// 唯一栈根（rec 环根着旧轮对象）；返回 buf[0] 供调用方比对。
//
//go:noinline
func recorder64(buf *[n64]*node, rec *recorder, seed uint64, wantID int64) *node {
	runtime.GC()
	atomic.AddInt64(&gcCycles, 1)
	p := buf[0]
	if p == nil {
		failf("phase=recorder64 seed=%d want_id=%d: buf[0]==nil（槽被错并/写丢失）", seed, wantID)
	}
	rec.add(p, nodeMagic(seed, wantID))
	_ = buf[n64-1]
	runtime.GC()
	atomic.AddInt64(&gcCycles, 1)
	return p
}

//go:noinline
func recorder256(buf *[n256]*node, rec *recorder, seed uint64, wantID int64) *node {
	runtime.GC()
	atomic.AddInt64(&gcCycles, 1)
	p := buf[0]
	if p == nil {
		failf("phase=recorder256 seed=%d want_id=%d: buf[0]==nil（槽被错并/写丢失）", seed, wantID)
	}
	rec.add(p, nodeMagic(seed, wantID))
	_ = buf[n256-1]
	runtime.GC()
	atomic.AddInt64(&gcCycles, 1)
	return p
}

//go:noinline
func recorder1024(buf *[n1024]*node, rec *recorder, seed uint64, wantID int64) *node {
	runtime.GC()
	atomic.AddInt64(&gcCycles, 1)
	p := buf[0]
	if p == nil {
		failf("phase=recorder1024 seed=%d want_id=%d: buf[0]==nil（槽被错并/写丢失）", seed, wantID)
	}
	rec.add(p, nodeMagic(seed, wantID))
	_ = buf[n1024-1]
	runtime.GC()
	atomic.AddInt64(&gcCycles, 1)
	return p
}

// depthJitter：按轮改变帧深的嵌套递归（每层持有栈局部数组 + GC 边界）。
//
//go:noinline
func depthJitter(seed uint64, d int, round int64) int64 {
	if d <= 0 {
		return 0
	}
	var tmp [32]*node
	base := round*100000 + 20000 + int64(d)*1000
	for j := 0; j < 32; j++ {
		tmp[j] = newNode(seed, base+int64(j))
	}
	runtime.GC()
	atomic.AddInt64(&gcCycles, 1)
	x := depthJitter(seed, d-1, round)
	for j := 0; j < 32; j += 8 {
		if tmp[j].v != nodeMagic(seed, base+int64(j)) {
			failf("phase=depthJitter seed=%d round=%d depth=%d j=%d: 变帧深后 canary 失配", seed, round, d, j)
		}
	}
	return x + 1
}

// f64：循环每轮 var buf [64]*node —— 同一 alloca 槽 lifetime 结束又重启。
//
//go:noinline
func f64(seed uint64, round, inner int64, rec *recorder) int64 {
	var checks int64
	for i := int64(0); i < inner; i++ {
		var buf [n64]*node
		base := round*100000 + i*100
		for j := 0; j < n64; j++ {
			buf[j] = newNode(seed, base+int64(j))
		}
		p := recorder64(&buf, rec, seed, base)
		if p != buf[0] {
			failf("phase=f64 seed=%d round=%d i=%d: recorder 返回值与 buf[0] 不一致（槽错并/二次写坏）", seed, round, i)
		}
		for j := 0; j < n64; j++ {
			if buf[j] == nil || buf[j].v != nodeMagic(seed, base+int64(j)) {
				failf("phase=f64 seed=%d round=%d i=%d j=%d: canary 失配（同块 lifetime 重启槽错并）", seed, round, i, j)
			}
		}
		checks++
		if i == inner-1 {
			checks += depthJitter(seed, int(round%6)+1, round)
		}
	}
	return checks
}

//go:noinline
func f256(seed uint64, round, inner int64, rec *recorder) int64 {
	var checks int64
	for i := int64(0); i < inner; i++ {
		var buf [n256]*node
		base := round*100000 + 500 + i*300
		for j := 0; j < n256; j++ {
			buf[j] = newNode(seed, base+int64(j))
		}
		p := recorder256(&buf, rec, seed, base)
		if p != buf[0] {
			failf("phase=f256 seed=%d round=%d i=%d: recorder 返回值与 buf[0] 不一致（槽错并/二次写坏）", seed, round, i)
		}
		for j := 0; j < n256; j += 8 {
			if buf[j] == nil || buf[j].v != nodeMagic(seed, base+int64(j)) {
				failf("phase=f256 seed=%d round=%d i=%d j=%d: canary 失配（同块 lifetime 重启槽错并）", seed, round, i, j)
			}
		}
		checks++
		if i == inner-1 {
			checks += depthJitter(seed, int(round%6)+1, round)
		}
	}
	return checks
}

//go:noinline
func f1024(seed uint64, round, inner int64, rec *recorder) int64 {
	var checks int64
	for i := int64(0); i < inner; i++ {
		var buf [n1024]*node
		base := round*100000 + 2000 + i*1100
		for j := 0; j < n1024; j++ {
			buf[j] = newNode(seed, base+int64(j))
		}
		p := recorder1024(&buf, rec, seed, base)
		if p != buf[0] {
			failf("phase=f1024 seed=%d round=%d i=%d: recorder 返回值与 buf[0] 不一致（槽错并/二次写坏）", seed, round, i)
		}
		for j := 0; j < n1024; j += 32 {
			if buf[j] == nil || buf[j].v != nodeMagic(seed, base+int64(j)) {
				failf("phase=f1024 seed=%d round=%d i=%d j=%d: canary 失配（同块 lifetime 重启槽错并）", seed, round, i, j)
			}
		}
		checks++
		if i == inner-1 {
			checks += depthJitter(seed, int(round%6)+1, round)
		}
	}
	return checks
}

// altLoop：同函数内两个同尺寸数组 buf/buf2 隔轮交替——StackColoring 的错并候选对。
//
//go:noinline
func altLoop(seed uint64, round, inner int64, rec *recorder) int64 {
	var checks int64
	for i := int64(0); i < inner; i++ {
		base := round*100000 + 5000 + i*300
		if i&1 == 0 {
			var buf [n256]*node
			for j := 0; j < n256; j++ {
				buf[j] = newNode(seed, base+int64(j))
			}
			p := recorder256(&buf, rec, seed, base)
			if p != buf[0] {
				failf("phase=altLoop/buf seed=%d round=%d i=%d: recorder 返回值与 buf[0] 不一致", seed, round, i)
			}
			for j := 0; j < n256; j += 32 {
				if buf[j] == nil || buf[j].v != nodeMagic(seed, base+int64(j)) {
					failf("phase=altLoop/buf seed=%d round=%d i=%d j=%d: canary 失配（槽错并）", seed, round, i, j)
				}
			}
		} else {
			var buf2 [n256]*node
			for j := 0; j < n256; j++ {
				buf2[j] = newNode(seed, base+int64(j))
			}
			p := recorder256(&buf2, rec, seed, base)
			if p != buf2[0] {
				failf("phase=altLoop/buf2 seed=%d round=%d i=%d: recorder 返回值与 buf2[0] 不一致", seed, round, i)
			}
			for j := 0; j < n256; j += 32 {
				if buf2[j] == nil || buf2[j].v != nodeMagic(seed, base+int64(j)) {
					failf("phase=altLoop/buf2 seed=%d round=%d i=%d j=%d: canary 失配（槽错并）", seed, round, i, j)
				}
			}
		}
		checks++
	}
	return checks
}

// twoSeg：`{var a; use(a)}; {var b; use(b)}` 兄弟作用域（同块 lifetime 重启典型）。
// 第一段的逃逸指针必须跨第二段与两轮 GC 后仍指向原对象。
//
//go:noinline
func twoSeg(seed uint64, round int64, rec *recorder) int64 {
	var checks int64
	var keep *node
	{
		var a [n64]*node
		base := round*100000 + 7000
		for j := 0; j < n64; j++ {
			a[j] = newNode(seed, base+int64(j))
		}
		keep = recorder64(&a, rec, seed, base)
		for j := 0; j < n64; j += 16 {
			if a[j] == nil || a[j].v != nodeMagic(seed, base+int64(j)) {
				failf("phase=twoSeg/a seed=%d round=%d j=%d: canary 失配", seed, round, j)
			}
		}
		checks++
	}
	runtime.GC()
	atomic.AddInt64(&gcCycles, 1)
	{
		var b [n64]*node
		base := round*100000 + 8000
		for j := 0; j < n64; j++ {
			b[j] = newNode(seed, base+int64(j))
		}
		_ = recorder64(&b, rec, seed, base)
		for j := 0; j < n64; j += 16 {
			if b[j] == nil || b[j].v != nodeMagic(seed, base+int64(j)) {
				failf("phase=twoSeg/b seed=%d round=%d j=%d: canary 失配", seed, round, j)
			}
		}
		checks++
	}
	runtime.GC()
	atomic.AddInt64(&gcCycles, 1)
	if keep == nil || keep.v != nodeMagic(seed, round*100000+7000) {
		failf("phase=twoSeg/keep seed=%d round=%d: 第一段指针跨第二段与 GC 后失效（槽错并/覆盖）", seed, round)
	}
	return checks
}

// recTree：#57725 形态——递归 + 条件分支声明同尺寸局部；本帧根跨递归与 GC 后仍须有效。
//
//go:noinline
func recTree(seed uint64, depth int, round int64, rec *recorder) int64 {
	if depth <= 0 {
		return 0
	}
	var keep *node
	var keepWant int64
	var checks int64
	base := round*100000 + 9000 + int64(depth)*700
	if (round+int64(depth))&1 == 0 {
		var a [n64]*node
		for j := 0; j < n64; j++ {
			a[j] = newNode(seed, base+int64(j))
		}
		keep = a[0]
		keepWant = base
		_ = recorder64(&a, rec, seed, base)
		checks++
	} else {
		var b [n64]*node
		for j := 0; j < n64; j++ {
			b[j] = newNode(seed, base+1000+int64(j))
		}
		keep = b[0]
		keepWant = base + 1000
		_ = recorder64(&b, rec, seed, base+1000)
		checks++
	}
	{
		var c [n64]*node
		for j := 0; j < n64; j++ {
			c[j] = newNode(seed, base+2000+int64(j))
		}
		_ = recorder64(&c, rec, seed, base+2000)
		checks++
	}
	runtime.GC()
	atomic.AddInt64(&gcCycles, 1)
	checks += recTree(seed, depth-1, round, rec)
	if keep == nil || keep.v != nodeMagic(seed, keepWant) {
		failf("phase=recTree seed=%d round=%d depth=%d: 递归返回后本帧根失效（#57725 形态：槽错并/栈扫描丢失）", seed, round, depth)
	}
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
	sel := int((r + int64(w.seed)) % 3)
	switch sel {
	case 0:
		c += f64(w.seed, r, 4, w.rec)
		c += f256(w.seed, r, 1, w.rec)
	case 1:
		c += f256(w.seed, r, 3, w.rec)
		c += f1024(w.seed, r, 1, w.rec)
	case 2:
		c += f1024(w.seed, r, 1, w.rec)
		c += f64(w.seed, r, 2, w.rec)
	}
	c += altLoop(w.seed, r, 4, w.rec)
	c += twoSeg(w.seed, r, w.rec)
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

// gcChurn：独立 GC 压力源。GOMAXPROCS=1 时用 Gosched+Sleep(1ms) 保持协作式调度。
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

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds frame_n=%d,%d,%d rec_cap=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed, seconds, workers, fixed, hb, n64, n256, n1024, recCap)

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
