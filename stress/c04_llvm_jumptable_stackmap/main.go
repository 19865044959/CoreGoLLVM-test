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

)

const scenario = "c04_llvm_jumptable_stackmap"

const (
	jtN   = 64 // 跳转表 case 数（密集 0..63）
	jtCap = 4  // 每 case 持指针数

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
}// recEntry：跨轮 keep 根锚（真实指针，GC 保活）+ 期望 canary。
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

// jtCase：每个 case 的负载——持 jtCap 个 canary 指针 + 入口 GC + 校验。
//
//go:noinline
func jtCase(seed uint64, round, c int64) int64 {
	var checks int64
	base := round*100000 + int64(c)*100
	var ps [jtCap]*node
	for j := 0; j < jtCap; j++ {
		ps[j] = newNode(seed, base+int64(j))
	}
	runtime.GC() // 跳转表目标后的紧邻 safepoint：pcdata 必须覆盖本 PC
	atomic.AddInt64(&gcCycles, 1)
	for j := 0; j < jtCap; j++ {
		if ps[j] == nil || ps[j].v != nodeMagic(seed, base+int64(j)) {
			failf("phase=jtCase seed=%d round=%d case=%d j=%d: canary 失配 got=%#x want=%#x（跳转表目标 pcdata 错位）", seed, round, c, j, ps[j].v, nodeMagic(seed, base+int64(j)))
		}
	}
	checks++
	return checks
}

// jtSwitch：密集 64-case 跳转表，每轮 seed 选 case。
//
//go:noinline
func jtSwitch(seed uint64, round int64) int64 {
	var checks int64
	c := (seed + uint64(round)*7) % jtN
	switch c {
	case 0:
		checks += jtCase(seed, round, 0)
	case 1:
		checks += jtCase(seed, round, 1)
	case 2:
		checks += jtCase(seed, round, 2)
	case 3:
		checks += jtCase(seed, round, 3)
	case 4:
		checks += jtCase(seed, round, 4)
	case 5:
		checks += jtCase(seed, round, 5)
	case 6:
		checks += jtCase(seed, round, 6)
	case 7:
		checks += jtCase(seed, round, 7)
	case 8:
		checks += jtCase(seed, round, 8)
	case 9:
		checks += jtCase(seed, round, 9)
	case 10:
		checks += jtCase(seed, round, 10)
	case 11:
		checks += jtCase(seed, round, 11)
	case 12:
		checks += jtCase(seed, round, 12)
	case 13:
		checks += jtCase(seed, round, 13)
	case 14:
		checks += jtCase(seed, round, 14)
	case 15:
		checks += jtCase(seed, round, 15)
	case 16:
		checks += jtCase(seed, round, 16)
	case 17:
		checks += jtCase(seed, round, 17)
	case 18:
		checks += jtCase(seed, round, 18)
	case 19:
		checks += jtCase(seed, round, 19)
	case 20:
		checks += jtCase(seed, round, 20)
	case 21:
		checks += jtCase(seed, round, 21)
	case 22:
		checks += jtCase(seed, round, 22)
	case 23:
		checks += jtCase(seed, round, 23)
	case 24:
		checks += jtCase(seed, round, 24)
	case 25:
		checks += jtCase(seed, round, 25)
	case 26:
		checks += jtCase(seed, round, 26)
	case 27:
		checks += jtCase(seed, round, 27)
	case 28:
		checks += jtCase(seed, round, 28)
	case 29:
		checks += jtCase(seed, round, 29)
	case 30:
		checks += jtCase(seed, round, 30)
	case 31:
		checks += jtCase(seed, round, 31)
	case 32:
		checks += jtCase(seed, round, 32)
	case 33:
		checks += jtCase(seed, round, 33)
	case 34:
		checks += jtCase(seed, round, 34)
	case 35:
		checks += jtCase(seed, round, 35)
	case 36:
		checks += jtCase(seed, round, 36)
	case 37:
		checks += jtCase(seed, round, 37)
	case 38:
		checks += jtCase(seed, round, 38)
	case 39:
		checks += jtCase(seed, round, 39)
	case 40:
		checks += jtCase(seed, round, 40)
	case 41:
		checks += jtCase(seed, round, 41)
	case 42:
		checks += jtCase(seed, round, 42)
	case 43:
		checks += jtCase(seed, round, 43)
	case 44:
		checks += jtCase(seed, round, 44)
	case 45:
		checks += jtCase(seed, round, 45)
	case 46:
		checks += jtCase(seed, round, 46)
	case 47:
		checks += jtCase(seed, round, 47)
	case 48:
		checks += jtCase(seed, round, 48)
	case 49:
		checks += jtCase(seed, round, 49)
	case 50:
		checks += jtCase(seed, round, 50)
	case 51:
		checks += jtCase(seed, round, 51)
	case 52:
		checks += jtCase(seed, round, 52)
	case 53:
		checks += jtCase(seed, round, 53)
	case 54:
		checks += jtCase(seed, round, 54)
	case 55:
		checks += jtCase(seed, round, 55)
	case 56:
		checks += jtCase(seed, round, 56)
	case 57:
		checks += jtCase(seed, round, 57)
	case 58:
		checks += jtCase(seed, round, 58)
	case 59:
		checks += jtCase(seed, round, 59)
	case 60:
		checks += jtCase(seed, round, 60)
	case 61:
		checks += jtCase(seed, round, 61)
	case 62:
		checks += jtCase(seed, round, 62)
	default:
		checks += jtCase(seed, round, 63)
	}
	// case 外的跳转表边界（default 目标）也要持针 + GC。
	var ps [jtCap]*node
	base := round*100000 + 9000
	for j := 0; j < jtCap; j++ {
		ps[j] = newNode(seed, base+int64(j))
	}
	runtime.GC()
	atomic.AddInt64(&gcCycles, 1)
	for j := 0; j < jtCap; j++ {
		if ps[j].v != nodeMagic(seed, base+int64(j)) {
			failf("phase=jtSwitch/edge seed=%d round=%d j=%d: 跳转表边界 pcdata 错位", seed, round, j)
		}
	}
	checks++
	return checks
}

// jtRecurse：跳转表 case 内深帧递归 + GC（深帧上跳转表目标）。
//
//go:noinline
func jtRecurse(seed uint64, depth int, round int64) int64 {
	if depth <= 0 {
		return 0
	}
	var checks int64
	base := round*100000 + 40000 + int64(depth)*1000
	var ps [jtCap]*node
	for j := 0; j < jtCap; j++ {
		ps[j] = newNode(seed, base+int64(j))
	}
	c := (seed + uint64(depth)*3) % jtN
	switch c {
	case 0:
		runtime.GC()
		atomic.AddInt64(&gcCycles, 1)
	default:
		runtime.GC()
		atomic.AddInt64(&gcCycles, 1)
	}
	for j := 0; j < jtCap; j++ {
		if ps[j].v != nodeMagic(seed, base+int64(j)) {
			failf("phase=jtRecurse seed=%d round=%d depth=%d j=%d: 深帧跳转表目标 canary 失配", seed, round, depth, j)
		}
	}
	checks++
	checks += jtRecurse(seed, depth-1, round)
	return checks
}

// jtNested：外层跳转表 + 内层稀疏 switch（二分树）嵌套，GC 落在内外切换处。
//
//go:noinline
func jtNested(seed uint64, round int64) int64 {
	var checks int64
	base := round*100000 + 80000
	var ps [jtCap]*node
	for j := 0; j < jtCap; j++ {
		ps[j] = newNode(seed, base+int64(j))
	}
	c := (seed + uint64(round)*11) % 8
	switch c {
	case 0, 1, 2, 3:
		var qs [jtCap]*node
		qbase := base + 100
		for j := 0; j < jtCap; j++ {
			qs[j] = newNode(seed, qbase+int64(j))
		}
		switch (seed + uint64(round)*13) % 4 {
		case 0:
			runtime.GC()
			atomic.AddInt64(&gcCycles, 1)
		case 1:
			runtime.GC()
			atomic.AddInt64(&gcCycles, 1)
		default:
			runtime.GC()
			atomic.AddInt64(&gcCycles, 1)
		}
		for j := 0; j < jtCap; j++ {
			if qs[j].v != nodeMagic(seed, qbase+int64(j)) {
				failf("phase=jtNested/q seed=%d round=%d j=%d: 内层 switch 目标 canary 失配", seed, round, j)
			}
		}
		checks++
	default:
		runtime.GC()
		atomic.AddInt64(&gcCycles, 1)
	}
	for j := 0; j < jtCap; j++ {
		if ps[j].v != nodeMagic(seed, base+int64(j)) {
			failf("phase=jtNested/p seed=%d round=%d j=%d: 外层跳转表目标 canary 失配", seed, round, j)
		}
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
	c += jtSwitch(w.seed, r)
	c += jtRecurse(w.seed, 4, r)
	c += jtNested(w.seed, r)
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

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds jtN=%d jtCap=%d rec_cap=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed, seconds, workers, fixed, hb, jtN, jtCap, recCap)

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
