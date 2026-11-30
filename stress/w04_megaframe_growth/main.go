// W04: MB 级帧栈复制（P0，covers [L04,L17,L05]）。
// 机制：单帧约 8MB 的栈上指针数组（常量上限），进入 mega 即从 ~8KB 初始栈触发超大型 morestack；
// 增长后稀疏赋值（每 4096 槽一个对象），中途再走一条 8MB 级深递归触发第二次整栈复制，
// 帧内 GC 后全量校验（非 nil canary + 其余必须为 nil），返回后栈释放 + FreeOSMemory。
//
// 帧大小方案：Go 1.24 编译器 MaxStackVarSize=128KB，单个 >128KB 的局部变量会被挪到堆
// （escape "too large for stack"），[1<<19]*node 无法留在栈上。因此用 64 个 [1<<14]*node
// 常量数组（每个 128KB，均在限制内）拼成一个整块 ~8MB 栈帧；STRESS_FRAME_MB 控制激活的
// chunk 数（8 chunk/MB）以及稀疏赋值/校验范围。默认 4MB 范围 → 128 个对象；帧本身恒为 8MB，
// 保证每层都是 MB 级 morestack/复制。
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
	scenario = "w04_megaframe_growth"

	chunkSlots   = 1 << 14 // 一个栈上 chunk：16384 个指针 = 128KB
	chunksPerMB  = 8       // 8 × 128KB = 1MB
	maxChunks    = 64      // 64 × 128KB = 8MB 常量帧上限
	sampleStride = 4096    // 每 4096 个槽放一个对象（1MB 范围 → 32 个，默认 4MB → 128 个）
)

type node struct {
	v    int64
	id   int64
	tag  int64
	next *node
}

var (
	beats      int64
	gcCycles   int64
	started    int64
	finished   int64
	megaCalls  int64
	slotChecks int64
	gSeed      uint64

	frameMB    = 4
	usedChunks = 4 * chunksPerMB
	spineDepth = 1024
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

// fillChunk 在栈帧增长之后填充稀疏指针槽；每 4096 槽一个对象，其余保持 nil。
// next 串成 chunk 内的逆序链，GC 后用它验证对象图指针没有被复制/扫描破坏。
//
//go:noinline
func fillChunk(seed int64, depth int, base int, s []*node) {
	var prev *node
	for j := 0; j < len(s); j += sampleStride {
		n := &node{
			v:    seed*1_000_003 + int64(base+j)*7 + 11,
			id:   int64(base + j),
			tag:  int64(depth),
			next: prev,
		}
		prev = n
		s[j] = n
	}
}

// checkChunk 全量校验一个 chunk：采样槽必须是内容正确的 canary 对象，
// 非采样槽必须仍为 nil；否则说明帧内指针图在 morestack 复制或 GC 栈扫描中损坏。
//
//go:noinline
func checkChunk(phase string, seed int64, depth, base int, s []*node) int64 {
	var sum int64
	for j := 0; j < len(s); j++ {
		if j%sampleStride != 0 {
			if s[j] != nil {
				failf("phase=%s seed=%d depth=%d base=%d slot=%d gomaxprocs=%d: 非采样槽位非 nil，帧内稀疏指针图损坏",
					phase, seed, depth, base, j, runtime.GOMAXPROCS(0))
			}
			continue
		}
		n := s[j]
		wantV := seed*1_000_003 + int64(base+j)*7 + 11
		if n == nil || n.v != wantV || n.id != int64(base+j) || n.tag != int64(depth) {
			failf("phase=%s seed=%d depth=%d base=%d slot=%d gomaxprocs=%d: canary 失配 (nil=%v v=%d want=%d id=%d tag=%d)",
				phase, seed, depth, base, j, runtime.GOMAXPROCS(0), n == nil, nodeV(n), wantV, nodeID(n), nodeTag(n))
		}
		if j == 0 {
			if n.next != nil {
				failf("phase=%s seed=%d depth=%d base=%d slot=%d: chunk 首槽 next 非 nil", phase, seed, depth, base, j)
			}
		} else if n.next != s[j-sampleStride] {
			failf("phase=%s seed=%d depth=%d base=%d slot=%d: 采样对象 next 链损坏", phase, seed, depth, base, j)
		}
		sum += n.v
	}
	atomic.AddInt64(&slotChecks, int64(len(s)))
	return sum
}

func nodeV(n *node) int64 {
	if n == nil {
		return -1
	}
	return n.v
}

func nodeID(n *node) int64 {
	if n == nil {
		return -1
	}
	return n.id
}

func nodeTag(n *node) int64 {
	if n == nil {
		return -1
	}
	return n.tag
}

// deepSpine 深递归：在 mega 大帧之下再增长/复制 8MB 级栈。
// 每层 8KB 帧（1024 个指针槽），默认 spineDepth=1024 → ~8MB；递归回来后校验本层指针槽。
//
//go:noinline
func deepSpine(d int, seed int64) int64 {
	var buf [1024]*node
	v0 := seed*31 + 1
	v1 := seed*31 + 2
	buf[0] = &node{v: v0, id: 0, tag: 99}
	buf[1023] = &node{v: v1, id: 1023, tag: 99}
	if d > 0 {
		r := deepSpine(d-1, seed+1)
		if buf[0] == nil || buf[0].v != v0 || buf[0].id != 0 || buf[0].tag != 99 ||
			buf[1023] == nil || buf[1023].v != v1 || buf[1023].id != 1023 || buf[1023].tag != 99 {
			failf("phase=spine seed=%d depth=%d gomaxprocs=%d: 深递归帧指针槽在 morestack/GC 后损坏", seed, d, runtime.GOMAXPROCS(0))
		}
		return r + v0 + v1
	}
	return v0 + v1
}

// mega 的 ~8MB 帧由 64 个 128KB 常量数组拼成；每个数组都低于 MaxStackVarSize。
// depth=0 表示最后一层；每层填充后先走 deepSpine，再递归下一层，然后帧内 GC，
// 最后对激活范围做全量校验。栈复制发生在 prologue 与本函数内各次调用点。
//
//go:noinline
func mega(depth int, seed int64) int64 {
	var a0 [chunkSlots]*node
	var a1 [chunkSlots]*node
	var a2 [chunkSlots]*node
	var a3 [chunkSlots]*node
	var a4 [chunkSlots]*node
	var a5 [chunkSlots]*node
	var a6 [chunkSlots]*node
	var a7 [chunkSlots]*node
	var a8 [chunkSlots]*node
	var a9 [chunkSlots]*node
	var a10 [chunkSlots]*node
	var a11 [chunkSlots]*node
	var a12 [chunkSlots]*node
	var a13 [chunkSlots]*node
	var a14 [chunkSlots]*node
	var a15 [chunkSlots]*node
	var a16 [chunkSlots]*node
	var a17 [chunkSlots]*node
	var a18 [chunkSlots]*node
	var a19 [chunkSlots]*node
	var a20 [chunkSlots]*node
	var a21 [chunkSlots]*node
	var a22 [chunkSlots]*node
	var a23 [chunkSlots]*node
	var a24 [chunkSlots]*node
	var a25 [chunkSlots]*node
	var a26 [chunkSlots]*node
	var a27 [chunkSlots]*node
	var a28 [chunkSlots]*node
	var a29 [chunkSlots]*node
	var a30 [chunkSlots]*node
	var a31 [chunkSlots]*node
	var a32 [chunkSlots]*node
	var a33 [chunkSlots]*node
	var a34 [chunkSlots]*node
	var a35 [chunkSlots]*node
	var a36 [chunkSlots]*node
	var a37 [chunkSlots]*node
	var a38 [chunkSlots]*node
	var a39 [chunkSlots]*node
	var a40 [chunkSlots]*node
	var a41 [chunkSlots]*node
	var a42 [chunkSlots]*node
	var a43 [chunkSlots]*node
	var a44 [chunkSlots]*node
	var a45 [chunkSlots]*node
	var a46 [chunkSlots]*node
	var a47 [chunkSlots]*node
	var a48 [chunkSlots]*node
	var a49 [chunkSlots]*node
	var a50 [chunkSlots]*node
	var a51 [chunkSlots]*node
	var a52 [chunkSlots]*node
	var a53 [chunkSlots]*node
	var a54 [chunkSlots]*node
	var a55 [chunkSlots]*node
	var a56 [chunkSlots]*node
	var a57 [chunkSlots]*node
	var a58 [chunkSlots]*node
	var a59 [chunkSlots]*node
	var a60 [chunkSlots]*node
	var a61 [chunkSlots]*node
	var a62 [chunkSlots]*node
	var a63 [chunkSlots]*node
	chunks := [maxChunks][]*node{a0[:], a1[:], a2[:], a3[:], a4[:], a5[:], a6[:], a7[:], a8[:], a9[:], a10[:], a11[:], a12[:], a13[:], a14[:], a15[:], a16[:], a17[:], a18[:], a19[:], a20[:], a21[:], a22[:], a23[:], a24[:], a25[:], a26[:], a27[:], a28[:], a29[:], a30[:], a31[:], a32[:], a33[:], a34[:], a35[:], a36[:], a37[:], a38[:], a39[:], a40[:], a41[:], a42[:], a43[:], a44[:], a45[:], a46[:], a47[:], a48[:], a49[:], a50[:], a51[:], a52[:], a53[:], a54[:], a55[:], a56[:], a57[:], a58[:], a59[:], a60[:], a61[:], a62[:], a63[:]}

	// 下面的写入发生在 prologue 为 ~8MB 帧完成 morestack 之后。
	for ci := 0; ci < usedChunks; ci++ {
		fillChunk(seed, depth, ci*chunkSlots, chunks[ci])
	}

	// 中途深递归：又一次增长/复制，把本帧及下方所有 mega 帧整体搬走。
	spine := deepSpine(spineDepth, seed)

	var child int64
	if depth > 0 {
		child = mega(depth-1, seed+1)
	}

	// 帧内 GC：栈扫描必须正确识别这 ~512K 个指针槽（默认激活 256K）。
	runtime.GC()

	var fsum int64
	for ci := 0; ci < usedChunks; ci++ {
		fsum += checkChunk("post-gc", seed, depth, ci*chunkSlots, chunks[ci])
	}
	atomic.AddInt64(&megaCalls, 1)
	return spine + child + fsum
}

func frameSum(seed int64, chunks int) int64 {
	var s int64
	for i := 0; i < chunks*chunkSlots; i += sampleStride {
		s += seed*1_000_003 + int64(i)*7 + 11
	}
	return s
}

func expectedSpine(d int, seed int64) int64 {
	var s int64
	for k := 0; k <= d; k++ {
		fs := seed + int64(k)
		s += fs*31 + 1 + fs*31 + 2
	}
	return s
}

// expectedMega 与 mega 的返回值和逐层结构完全对应。
func expectedMega(depth int, seed int64) int64 {
	var s int64
	for k := 0; k <= depth; k++ {
		fs := seed + int64(k)
		s += frameSum(fs, usedChunks)
		s += expectedSpine(spineDepth, fs)
	}
	return s
}

type worker struct {
	id     int64
	seed   uint64
	next   int64
	rounds int64
}

func (w *worker) round(r int64) {
	layers := 2 + int(r%3) // 2–4 层 mega，每层 ~8MB 栈
	seed := int64(w.seed) + r*1_000_003

	// 每轮用一个全新 goroutine 跑递归：它从 ~8KB 初始栈开始，第一次 mega 调用
	// 必然触发 MB 级 morestack；返回后 goroutine 退出，整块大栈释放。
	got := make(chan int64, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		got <- mega(layers-1, seed)
	}()
	sum := <-got
	<-done
	if want := expectedMega(layers-1, seed); sum != want {
		failf("phase=mega worker=%d round=%d seed=%d layers=%d: checksum=%d want=%d", w.id, r, w.seed, layers, sum, want)
	}

	runtime.GC()
	if r%2 == 0 {
		// 栈收缩/归还：GC + scavenge 后，用新的小栈 goroutine 再做一次 8MB 帧增长。
		debug.FreeOSMemory()
		got2 := make(chan int64, 1)
		go func() { got2 <- mega(0, seed+777) }()
		if s2, want := <-got2, expectedMega(0, seed+777); s2 != want {
			failf("phase=shrink worker=%d round=%d seed=%d: post-shrink checksum=%d want=%d", w.id, r, w.seed, s2, want)
		}
	}

	w.rounds++
	atomic.AddInt64(&beats, 1)
}

func (w *worker) run(deadline time.Time, seconds int, fixed int64) {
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
		w.next = r + 1
		r++
	}
}

// gcChurn 后台 GC 压力；GOMAXPROCS=1（window/soak-single）时让出。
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
				failf("phase=watchdog seed=%d: 无 worker 进展 %s (beats=%d)", gSeed, time.Since(lastChange), cur)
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

// 把 fatal/panic 的 crash 文本写到 runner 指定的文件（core 不可用的环境用）。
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

func frameMBFromEnv() int {
	switch v := envInt("STRESS_FRAME_MB", 4, 1, 8); v {
	case 1, 2, 4, 8:
		return v
	default:
		return 4
	}
}

func main() {
	setupCrashOutput()
	seconds := envInt("STRESS_SECONDS", 60, 0, 86400)
	workers := envInt("STRESS_WORKERS", 2, 1, 8)
	hb := envInt("STRESS_HEARTBEAT", 5, 1, 60)
	seed := envSeed(1)
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", 8, 1, 1000000))
	gSeed = seed
	frameMB = frameMBFromEnv()
	usedChunks = frameMB * chunksPerMB
	spineDepth = envInt("STRESS_SPINE_DEPTH", 1024, 64, 4096)
	debug.SetMaxStack(1 << 30) // 单 goroutine 上限 1GB，防意外

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds frame_mb=%d frame_bytes=%d chunks=%d chunk_slots=%d spine_depth=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed, seconds, workers, fixed, hb,
		frameMB, maxChunks*chunkSlots*8, usedChunks, chunkSlots, spineDepth)

	var m0 runtime.MemStats
	runtime.ReadMemStats(&m0)
	baseGoroutines := runtime.NumGoroutine()
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)

	ws := make([]*worker, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		w := &worker{id: int64(i), seed: seed*1000 + uint64(i) + 1}
		ws[i] = w
		wg.Add(1)
		go func(w *worker) {
			defer wg.Done()
			w.run(deadline, seconds, fixed)
		}(w)
	}
	stop := make(chan struct{})
	var aux sync.WaitGroup
	aux.Add(1)
	go gcChurn(stop, &aux)
	aux.Add(1)
	go watchdog(time.Duration(hb)*time.Second, stop, &aux)

	wg.Wait()
	close(stop)
	aux.Wait()

	if s, f := atomic.LoadInt64(&started), atomic.LoadInt64(&finished); s != int64(workers) || f != s {
		failf("phase=final seed=%d: started=%d finished=%d workers=%d", seed, s, f, workers)
	}
	var roundsTotal int64
	for _, w := range ws {
		roundsTotal += w.rounds
		if seconds == 0 && w.next != fixed {
			failf("phase=final seed=%d worker=%d: rounds=%d want=%d", seed, w.id, w.next, fixed)
		}
	}
	if roundsTotal == 0 {
		failf("phase=final seed=%d: no rounds completed", seed)
	}

	// quiesce：回收最后一轮的大栈后再看 goroutine 基线。
	debug.FreeOSMemory()
	ng := waitGoroutines(baseGoroutines, 10*time.Second)
	if ng > baseGoroutines+4 {
		failf("phase=final seed=%d: goroutines baseline=%d after=%d: goroutine leak", seed, baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d mega_calls=%d slot_checks=%d gc_churn=%d num_gc=%d heap_alloc=%d heap_objects=%d stack_inuse_before=%d stack_inuse=%d stack_sys=%d goroutines=%d frame_mb=%d chunks=%d\n",
		roundsTotal, atomic.LoadInt64(&megaCalls), atomic.LoadInt64(&slotChecks), atomic.LoadInt64(&gcCycles),
		m.NumGC, m.HeapAlloc, m.HeapObjects, m0.StackInuse, m.StackInuse, m.StackSys, ng, frameMB, usedChunks)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
