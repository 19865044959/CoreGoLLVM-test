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

const scenario = "c03_llvm_wide_store_slot"

const (
	nP = 4 // 相邻指针数组
	nS = 2 // 相邻标量槽数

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

// adjPair：指针数组 × 标量相邻（宽写配对面：标量对写与指针槽相邻，若宽写
// 越界/配对错 → 指针槽被覆写 → GC 后 canary 失配）。
//
//go:noinline
func adjPair(seed uint64, round int64) int64 {
	var checks int64
	base := round*100000 + 1000
	var p [nP]*node
	for j := 0; j < nP; j++ {
		p[j] = newNode(seed, base+int64(j))
	}
	var v [nS]int64
	for j := 0; j < nS; j++ {
		v[j] = int64(base) + int64(j)*3
	}
	runtime.GC()
	atomic.AddInt64(&gcCycles, 1)
	for j := 0; j < nP; j++ {
		if p[j] == nil || p[j].v != nodeMagic(seed, base+int64(j)) {
			failf("phase=adjPair/p seed=%d round=%d j=%d: 指针槽被覆写 got=%#x want=%#x（宽写越界/配对错）", seed, round, j, p[j].v, nodeMagic(seed, base+int64(j)))
		}
	}
	for j := 0; j < nS; j++ {
		if v[j] != int64(base)+int64(j)*3 {
			failf("phase=adjPair/v seed=%d round=%d j=%d: 标量槽失配（宽写半写窗口）", seed, round, j)
		}
	}
	checks++
	for j := 0; j < nS; j++ {
		v[j] = int64(base) + 100 + int64(j)
	}
	runtime.GC()
	atomic.AddInt64(&gcCycles, 1)
	for j := 0; j < nP; j++ {
		if p[j].v != nodeMagic(seed, base+int64(j)) {
			failf("phase=adjPair/p2 seed=%d round=%d j=%d: 标量改写后指针槽被破坏", seed, round, j)
		}
	}
	checks++
	return checks
}

// copyT：栈→栈整拷对象（含指针字段），宽写/memmove 路径。
type copyT struct {
	p  *node
	p2 *node
	a  int64
	b  int64
}

// structCopy：`*dst = *src` 栈对栈整拷 → GC → 全字段校验；dst 与相邻指针局部
// 共同暴露"宽写覆盖相邻槽"。
//
//go:noinline
func structCopy(seed uint64, round int64) int64 {
	var checks int64
	base := round*100000 + 4000
	src := copyT{p: newNode(seed, base), p2: newNode(seed, base+1), a: int64(base) + 5, b: int64(base) + 6}
	var dst copyT
	var neighbor [nP]*node
	for j := 0; j < nP; j++ {
		neighbor[j] = newNode(seed, base+100+int64(j))
	}
	dst = src
	runtime.GC()
	atomic.AddInt64(&gcCycles, 1)
	if dst.p == nil || dst.p.v != nodeMagic(seed, base) {
		failf("phase=structCopy/p seed=%d round=%d: dst.p 失配（整拷半写/字段错位）", seed, round)
	}
	if dst.p2 == nil || dst.p2.v != nodeMagic(seed, base+1) {
		failf("phase=structCopy/p2 seed=%d round=%d: dst.p2 失配", seed, round)
	}
	if dst.a != int64(base)+5 || dst.b != int64(base)+6 {
		failf("phase=structCopy/ab seed=%d round=%d: dst 标量字段失配", seed, round)
	}
	for j := 0; j < nP; j++ {
		if neighbor[j].v != nodeMagic(seed, base+100+int64(j)) {
			failf("phase=structCopy/neighbor seed=%d round=%d j=%d: 相邻局部被整拷覆盖（宽写越界）", seed, round, j)
		}
	}
	checks++
	src2 := copyT{p: newNode(seed, base+200), p2: newNode(seed, base+201), a: int64(base) + 50, b: int64(base) + 60}
	src = src2
	dst = src
	runtime.GC()
	atomic.AddInt64(&gcCycles, 1)
	if dst.p.v != nodeMagic(seed, base+200) || dst.p2.v != nodeMagic(seed, base+201) {
		failf("phase=structCopy/2 seed=%d round=%d: 二次整拷后 canary 失配", seed, round)
	}
	checks++
	return checks
}

// hdrWide：slice 头（ptr,len,cap 三字）与相邻指针局部；半写窗口（GC 落在
// 头部字段写完后、其余局部写前）——宽写若覆盖相邻指针槽 → FAIL。
//
//go:noinline
func hdrWide(seed uint64, round int64) int64 {
	var checks int64
	base := round*100000 + 7000
	var adj [nP]*node
	for j := 0; j < nP; j++ {
		adj[j] = newNode(seed, base+int64(j))
	}
	sl := make([]*node, 4)
	for j := 0; j < len(sl); j++ {
		sl[j] = newNode(seed, base+100+int64(j))
	}
	runtime.GC()
	atomic.AddInt64(&gcCycles, 1)
	if len(sl) != 4 || cap(sl) != 4 || sl[0] == nil || sl[0].v != nodeMagic(seed, base+100) {
		failf("phase=hdrWide seed=%d round=%d: slice 头/内容失配（宽写半写窗口）", seed, round)
	}
	for j := 0; j < nP; j++ {
		if adj[j].v != nodeMagic(seed, base+int64(j)) {
			failf("phase=hdrWide/adj seed=%d round=%d j=%d: 相邻指针槽被宽写覆盖", seed, round, j)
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
	c += adjPair(w.seed, r)
	c += structCopy(w.seed, r)
	c += hdrWide(w.seed, r)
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

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds nP=%d nS=%d rec_cap=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed, seconds, workers, fixed, hb, nP, nS, recCap)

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
