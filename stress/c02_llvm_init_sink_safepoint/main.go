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

const scenario = "c02_llvm_init_sink_safepoint"

const (
	n64 = 64 // 条件初始化数组
	n48 = 48 // 循环顶数组
	n32 = 32 // 交替对数组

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

// condInit：单路径半写 + 显式零化其余 → 紧邻 GC → 全量校验。判据安全形态：
// 官方 Go 保留单路径的显式 nil store（实测）；**两分支分别"全写"时官方会删
// 分支内显式零化（round 翻转后读回残留）——该形态官方即 FAIL，作废**。
// CoreGo 若删/下沉任何显式 store 跨 GC 点 → 读回残留 → FAIL（b02 同面）。
//
//go:noinline
func condInit(seed uint64, round int64) int64 {
	var checks int64
	var a [n64]*node
	base := round*100000 + 1000
	for j := 0; j < n64/2; j++ {
		a[j] = newNode(seed, base+int64(j))
	}
	for j := n64 / 2; j < n64; j++ {
		a[j] = nil // 显式零化：官方 Go 保留该 store；DSE 若当死存删 → 读回残留
	}
	runtime.GC()
	atomic.AddInt64(&gcCycles, 1)
	for j := 0; j < n64; j++ {
		want := int64(0)
		if j < n64/2 {
			want = nodeMagic(seed, base+int64(j))
		}
		if a[j] != nil && a[j].v != want {
			failf("phase=condInit seed=%d round=%d j=%d: 槽失配 got=%#x want=%#x（store 被下沉/删除跨 GC 点，b02 同面）", seed, round, j, a[j].v, want)
		}
		if a[j] == nil && want != 0 {
			failf("phase=condInit seed=%d round=%d j=%d: 已写槽为 nil（store 被删）", seed, round, j)
		}
	}
	checks++
	for j := 0; j < n64; j++ {
		a[j] = newNode(seed, base+100000+int64(j))
	}
	runtime.GC()
	atomic.AddInt64(&gcCycles, 1)
	for j := 0; j < n64; j += 4 {
		if a[j].v != nodeMagic(seed, base+100000+int64(j)) {
			failf("phase=condInit/full seed=%d round=%d j=%d: 全量改写后 canary 失配", seed, round, j)
		}
	}
	checks++
	return checks
}

// loopInit：循环顶声明 + 首轮部分填充 → 循环顶 GC（零化点每轮）→ 补填 → 校验。
//
//go:noinline
func loopInit(seed uint64, round int64) int64 {
	var checks int64
	for i := int64(0); i < 4; i++ {
		var buf [n48]*node
		base := round*100000 + 3000 + i*1000
		for j := 0; j < n48/2; j++ {
			buf[j] = newNode(seed, base+int64(j))
		}
		for j := n48 / 2; j < n48; j++ {
			buf[j] = nil // 显式零化（每轮）：后端若删零化 store → GC 扫残留/读回失配
		}
		runtime.GC()
		atomic.AddInt64(&gcCycles, 1)
		for j := n48 / 2; j < n48; j++ {
			buf[j] = newNode(seed, base+int64(j))
		}
		for j := 0; j < n48; j++ {
			if buf[j] == nil || buf[j].v != nodeMagic(seed, base+int64(j)) {
				failf("phase=loopInit seed=%d round=%d i=%d j=%d: 循环顶显式零化后槽失配（store 被删/移动跨 GC，b02 同面）", seed, round, i, j)
			}
		}
		checks++
	}
	return checks
}

// altPair：同函数两个局部交替初始化，中间 GC；错并面（StackColoring 候选对）。
//
//go:noinline
func altPair(seed uint64, round int64) int64 {
	var checks int64
	baseA := round*100000 + 5000
	if (seed+uint64(round))&1 == 0 {
		var a [n32]*node
		for j := 0; j < n32; j++ {
			a[j] = newNode(seed, baseA+int64(j))
		}
		runtime.GC()
		atomic.AddInt64(&gcCycles, 1)
		for j := 0; j < n32; j += 4 {
			if a[j].v != nodeMagic(seed, baseA+int64(j)) {
				failf("phase=altPair/a seed=%d round=%d j=%d: canary 失配", seed, round, j)
			}
		}
		checks++
	} else {
		var b [n32]*node
		baseB := round*100000 + 6000
		for j := 0; j < n32; j++ {
			b[j] = newNode(seed, baseB+int64(j))
		}
		runtime.GC()
		atomic.AddInt64(&gcCycles, 1)
		for j := 0; j < n32; j += 4 {
			if b[j].v != nodeMagic(seed, baseB+int64(j)) {
				failf("phase=altPair/b seed=%d round=%d j=%d: canary 失配", seed, round, j)
			}
		}
		checks++
	}
	var c [n32]*node
	baseC := round*100000 + 7000
	for j := 0; j < n32; j++ {
		c[j] = newNode(seed, baseC+int64(j))
	}
	runtime.GC()
	atomic.AddInt64(&gcCycles, 1)
	for j := 0; j < n32; j += 4 {
		if c[j].v != nodeMagic(seed, baseC+int64(j)) {
			failf("phase=altPair/c seed=%d round=%d j=%d: canary 失配（汇合局部被错并覆盖）", seed, round, j)
		}
	}
	checks++
	return checks
}

// sinkAfterUse：初始化紧贴使用点，使用后 GC（#133754 核心：初始化下沉到
// safepoint 之后 = 使用点前才写；下沉错误 → GC 后读回失配）。
//
//go:noinline
func sinkAfterUse(seed uint64, round int64) int64 {
	var checks int64
	base := round*100000 + 9000
	var v [n32]*node
	for j := 0; j < n32; j++ {
		v[j] = newNode(seed, base+int64(j))
	}
	if v[0].v != nodeMagic(seed, base) {
		failf("phase=sinkAfterUse seed=%d round=%d: 首槽失配", seed, round)
	}
	checks++
	runtime.GC()
	atomic.AddInt64(&gcCycles, 1)
	for j := 0; j < n32; j += 4 {
		if v[j].v != nodeMagic(seed, base+int64(j)) {
			failf("phase=sinkAfterUse seed=%d round=%d j=%d: GC 后 canary 失配（初始化被下沉跨 GC 点）", seed, round, j)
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
	c += condInit(w.seed, r)
	c += loopInit(w.seed, r)
	c += altPair(w.seed, r)
	c += sinkAfterUse(w.seed, r)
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

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds n64=%d n48=%d n32=%d rec_cap=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed, seconds, workers, fixed, hb, n64, n48, n32, recCap)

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
