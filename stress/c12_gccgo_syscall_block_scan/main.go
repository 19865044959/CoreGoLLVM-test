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
	"syscall"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

)

const scenario = "c12_gccgo_syscall_block_scan"

const (
	scDepth = 24  // reader 深递归层数
	scCap   = 16  // 每层持针数
	gcStorm = 96  // 阻塞期 GC 风暴次数
	recCap  = 2048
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

// scReader：深递归持针 → 最深帧 raw read 长阻塞（syscall 阻塞扫描通路）。
// 唤醒后逐层校验（每层 canary 必须完整——阻塞期 GC 若漏扫深帧 → 对象回收）。
//
//go:noinline
func scReader(seed uint64, depth int, round int64, fd int, ok *bool) {
	base := round*100000 + int64(depth)*1000
	var ps [scCap]*node
	for j := 0; j < scCap; j++ {
		ps[j] = newNode(seed, base+int64(j))
	}
	if depth <= 0 {
		// 最深帧：raw syscall 长阻塞。
		var buf [1]byte
		if _, err := syscall.Read(fd, buf[:]); err != nil {
			*ok = false
		}
	} else {
		scReader(seed, depth-1, round, fd, ok)
	}
	for j := 0; j < scCap; j += 4 {
		if ps[j] == nil || ps[j].v != nodeMagic(seed, base+int64(j)) {
			failf("phase=scReader seed=%d round=%d depth=%d j=%d: 阻塞期 GC 后深帧 canary 失配（信号展开扫描漏根）", seed, round, depth, j)
		}
	}
}

// scBlockRound：一轮——reader 阻塞 + GC 风暴 + 唤醒 + 校验。
//
//go:noinline
func scBlockRound(seed uint64, round int64, fd int) int64 {
	var checks int64
	ok := true
	done := make(chan struct{})
	go func() {
		scReader(seed, scDepth, round, fd, &ok)
		close(done)
	}()
	// 等 reader 进入阻塞（读 fd 未就绪 → syscall 挂起）；sleep 给调度窗口。
	for i := 0; i < gcStorm; i++ {
		runtime.GC()
		atomic.AddInt64(&gcCycles, 1)
	}
	// 唤醒。
	buf := []byte{1}
	if _, err := syscall.Write(fd+1, buf); err != nil {
		failf("phase=scBlockRound seed=%d round=%d: pipe write 失败: %v", seed, round, err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		failf("phase=scBlockRound seed=%d round=%d: reader 未唤醒（阻塞泄漏）", seed, round)
	}
	if !ok {
		failf("phase=scBlockRound seed=%d round=%d: reader syscall 失败", seed, round)
	}
	checks++
	return checks
}

// scDouble：双 reader 同 pipe（并发阻塞扫描面）。
//
//go:noinline
func scDouble(seed uint64, round int64, fd int) int64 {
	var checks int64
	ok1, ok2 := true, true
	d1 := make(chan struct{})
	d2 := make(chan struct{})
	go func() { scReader(seed, scDepth/2, round, fd, &ok1); close(d1) }()
	go func() { scReader(seed+1, scDepth/2, round, fd, &ok2); close(d2) }()
	for i := 0; i < gcStorm/2; i++ {
		runtime.GC()
		atomic.AddInt64(&gcCycles, 1)
	}
	buf := []byte{1, 2}
	if _, err := syscall.Write(fd+1, buf); err != nil {
		failf("phase=scDouble seed=%d round=%d: pipe write 失败: %v", seed, round, err)
	}
	select {
	case <-d1:
	case <-time.After(5 * time.Second):
		failf("phase=scDouble seed=%d round=%d: reader1 未唤醒", seed, round)
	}
	select {
	case <-d2:
	case <-time.After(5 * time.Second):
		failf("phase=scDouble seed=%d round=%d: reader2 未唤醒", seed, round)
	}
	if !ok1 || !ok2 {
		failf("phase=scDouble seed=%d round=%d: reader syscall 失败", seed, round)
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
	fds    [2]int
}

func (w *worker) round(r int64) {
	var c int64
	c += scBlockRound(w.seed, r, w.fds[0])
	c += scDouble(w.seed, r, w.fds[0])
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

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds scDepth=%d scCap=%d gcStorm=%d rec_cap=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed, seconds, workers, fixed, hb, scDepth, scCap, gcStorm, recCap)

	baseGoroutines := runtime.NumGoroutine()
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	ws := make([]*worker, workers)
	for i := 0; i < workers; i++ {
		ws[i] = &worker{
			id:   int64(i),
			seed: seed*1_000_003 + uint64(i+1)*7919,
			rec:  &recorder{},
		}
		fds := make([]int, 2)
		if err := syscall.Pipe(fds); err == nil {
			ws[i].fds = [2]int{fds[0], fds[1]}
		} else {
			failf("phase=main seed=%d: pipe 创建失败: %v", seed, err)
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
