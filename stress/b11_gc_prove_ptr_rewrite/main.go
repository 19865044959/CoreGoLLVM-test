// B11: prove 重写指针地址运算（P0）。
//
// go#71932（fixedbugs/issue71932.go）：prove 消掉边界检查后，`p := &t[i*j-1]` 被重写为
// `q := &t[i*j]; *(q-1)=0`——q 在 i*j == len(t) 时指向分配末端外（one-past），若 q 在中间
// safepoint（GC）存活，GC 扫描到越界指针 → "found pointer to free object"。
//
// 本场景五形态复刻（数组 / 切片减常数 / 乘加 / 除法取整 / 字符串字节），全部访问由守卫
// 保证界内合法：stock 上必须全绿（-race/checkptr 干净）；若后端重写产生越界指针并驻留
// GC 窗口 → 崩溃即命中。校验：p 解引用值 == 期望 canary（写 → GC → 读三段），终轮全量复核。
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
	scenario = "b11_gc_prove_ptr_rewrite"

	arrN      = 16 // 数组形态边长：new([arrN*arrN]cell) 编译期边界（fixedbugs 复刻）
	slcN      = 96 // 切片形态长度（1..4 可整除 → i*j 能精确触界 len）
	maxWorker = 8
)

type cell struct {
	v   int64
	p   *cell
	pad [2]uint64
}

func cellMagic(seed uint64, idx int64) int64 {
	x := seed + uint64(idx)*0x9E3779B97F4A7C15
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

func byteCanary(seed uint64, idx int) byte {
	return byte((idx + int(seed)) % 251)
}

func makeStringBytes(seed uint64, n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = byteCanary(seed, i)
	}
	return string(b)
}

var (
	beats          int64
	gcCycles       int64
	checks         int64
	probes         int64
	workersStarted int64
	workersDone    int64
	gSeed          uint64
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

func checkCell(c *cell, seed uint64, idx int64, phase string, r int64, where string) {
	if c == nil {
		failf("phase=%s round=%d seed=%d %s: nil *cell (prove 重写/UAF)", phase, r, seed, where)
	}
	if c.v != cellMagic(seed, idx) {
		failf("phase=%s round=%d seed=%d %s: canary mismatch idx=%d v=%#x want=%#x (prove 重写/UAF)",
			phase, r, seed, where, idx, c.v, cellMagic(seed, idx))
	}
	atomic.AddInt64(&checks, 1)
}

// probeArray 复刻 fixedbugs/issue71932.go 形态：数组指针 + 编译期边界。
// 守卫使 i,j ∈ [1,arrN] ⇒ i*j-1 ∈ [0, arrN²-1] 恒界内；重写形态 q=&t[i*j] 在
// i*j == arrN² 时 one-past——q 若在 GC 点存活即命中。
//
//go:noinline
func probeArray(t *[arrN * arrN]cell, i, j int, seed uint64, r int64, doGC bool) {
	if i == 0 || i > arrN || j == 0 || j > arrN {
		return // prove 依据此守卫消界（同 fixedbugs）
	}
	idx := i*j - 1
	p := &t[idx]
	p.v = cellMagic(seed, int64(idx))
	if doGC {
		runtime.GC() // p（或重写形态 q=&t[i*j]）在 safepoint 必须有效
	}
	checkCell(p, seed, int64(idx), "array", r, "p")
	atomic.AddInt64(&probes, 1)
}

// probeSliceMinus：&t[i*j-k]（k ≥ 1）。守卫 ⇒ idx = i*j-k ∈ [0, len-1] 恒界内；
// 重写形态 q=&t[i*j-k+1] 在 i*j == len(t) 时 one-past。
//
//go:noinline
func probeSliceMinus(t []cell, i, j, k int, seed uint64, r int64, doGC bool) {
	if i < 1 || i*j < k || i*j > len(t) {
		return
	}
	idx := i*j - k
	p := &t[idx]
	p.v = cellMagic(seed, int64(idx))
	if doGC {
		runtime.GC()
	}
	checkCell(p, seed, int64(idx), "slice.minus", r, "p")
	atomic.AddInt64(&probes, 1)
}

// probeSlicePlus：&t[i*j+off]（off ≥ 0）。守卫 ⇒ idx = i*j+off ∈ [0, len-1] 恒界内；
// 重写形态 q=&t[i*j+off+1] 在 i*j+off == len-1 时 one-past。
//
//go:noinline
func probeSlicePlus(t []cell, i, j, off int, seed uint64, r int64, doGC bool) {
	if i < 1 || i*j+off >= len(t) {
		return
	}
	idx := i*j + off
	p := &t[idx]
	p.v = cellMagic(seed, int64(idx))
	if doGC {
		runtime.GC()
	}
	checkCell(p, seed, int64(idx), "slice.plus", r, "p")
	atomic.AddInt64(&probes, 1)
}

// probeSliceDiv：除法取整索引 idx = (i*j)/d。守卫 ⇒ idx ∈ [1, len] ⇒ 访问 idx-1 ∈ [0, len-1]
// 恒界内；重写形态 q=&t[idx] 在 idx == len(t) 时 one-past。
//
//go:noinline
func probeSliceDiv(t []cell, i, j, d int, seed uint64, r int64, doGC bool) {
	idx := (i * j) / d
	if idx == 0 || idx > len(t) {
		return
	}
	p := &t[idx-1]
	p.v = cellMagic(seed, int64(idx-1))
	if doGC {
		runtime.GC()
	}
	checkCell(p, seed, int64(idx-1), "slice.div", r, "p")
	atomic.AddInt64(&probes, 1)
}

// probeStrBytes：字符串字节读面（string 不可取址，经 []byte 转换后取址——合法取址面）。
// 守卫同 minus 形态；idx = i*j-k ∈ [0, len-1] 恒界内。
//
//go:noinline
func probeStrBytes(b []byte, i, j, k int, seed uint64, r int64, doGC bool) {
	if i < 1 || i*j < k || i*j > len(b) {
		return
	}
	idx := i*j - k
	p := &b[idx]
	*p = byteCanary(seed, idx)
	if doGC {
		runtime.GC()
	}
	if *p != byteCanary(seed, idx) {
		failf("phase=str round=%d seed=%d: byte canary mismatch idx=%d got=%d want=%d (prove 重写/UAF)",
			r, seed, idx, *p, byteCanary(seed, idx))
	}
	atomic.AddInt64(&probes, 1)
	atomic.AddInt64(&checks, 1)
}

type worker struct {
	id     int64
	seed   uint64
	rounds int64
	keep   []cell             // 终轮切片留样（quiesce 后 final GC 复核）
	keepB  []byte             // 终轮字节留样
	keepA  *[arrN * arrN]cell // 终轮数组留样
}

func (w *worker) round(r int64) {
	seed := w.seed
	// 切片形态：j 为 seed 派生的循环不变量，i 为循环变量（任务指定形态）。
	t := make([]cell, slcN)
	for idx := range t {
		t[idx].v = cellMagic(seed, int64(idx))
	}
	j := 1 + int(seed>>8)%4 // 1..4；slcN=96 可被整除 → i*j 精确触界 len
	d := 1 + int(seed>>4)%3
	off := int(seed>>12) % 3
	k := 1 + int(seed>>6)%3
	gcEvery := 2 + int(seed)%3 // 循环内每 N 轮 GC
	for i := 1; i*j <= slcN; i++ {
		doGC := i%gcEvery == 0
		probeSliceMinus(t, i, j, k, seed, r, doGC)
		probeSlicePlus(t, i, j, off, seed, r, doGC)
		probeSliceDiv(t, i, j, d, seed, r, doGC)
	}

	// 字符串字节形态（[]byte 转换 + 同 j 循环不变量）。
	b := []byte(makeStringBytes(seed, slcN))
	kb := 1 + int(seed>>10)%3
	for i := 1; i*j <= slcN; i++ {
		probeStrBytes(b, i, j, kb, seed, r, i%gcEvery == 0)
	}

	// 数组形态（fixedbugs 复刻）：编译期边界 new([arrN*arrN]cell)，每轮 GC。
	tarr := new([arrN * arrN]cell)
	for idx := range tarr {
		tarr[idx].v = cellMagic(seed, int64(idx))
	}
	ja := arrN // 固定 arrN：i=ja 时 i*ja == arrN*arrN 精确触界
	for i := 1; i <= arrN; i++ {
		probeArray(tarr, i, ja, seed, r, true)
	}

	// 全量终验：所有写入过的槽仍持有期望 canary。
	for idx := range t {
		checkCell(&t[idx], seed, int64(idx), "verify", r, "t")
	}
	for idx := range b {
		if b[idx] != byteCanary(seed, idx) {
			failf("phase=verify round=%d seed=%d: byte canary mismatch idx=%d got=%d want=%d",
				r, seed, idx, b[idx], byteCanary(seed, idx))
		}
	}
	for idx := range tarr {
		checkCell(&tarr[idx], seed, int64(idx), "verify", r, "tarr")
	}

	// 留样：quiesce 后 final GC 再复核（对象不因留样错误存活/死亡）。
	w.keep = t
	w.keepB = b
	w.keepA = tarr
	atomic.AddInt64(&beats, 1)
}

func (w *worker) run(seconds int, deadline time.Time, fixed int64) {
	atomic.AddInt64(&workersStarted, 1)
	defer atomic.AddInt64(&workersDone, 1)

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
		w.rounds++
		r++
	}
}

// gcChurn：持续分配小垃圾 + 连续 runtime.GC()（probe 中间 safepoint 之外再叠加 GC 压力）。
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
				failf("phase=watchdog seed=%d: no progress for %s (beats=%d)", gSeed, time.Since(lastChange), cur)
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
	workers := envInt("STRESS_WORKERS", 4, 1, maxWorker)
	hb := envInt("STRESS_HEARTBEAT", 5, 1, 60)
	seed := envSeed(1)
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", 32, 1, 1000000))
	gSeed = seed

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds arrN=%d slcN=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed, seconds, workers, fixed, hb, arrN, slcN)

	baseGoroutines := runtime.NumGoroutine()
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)

	ws := make([]*worker, workers)
	for i := 0; i < workers; i++ {
		ws[i] = &worker{id: int64(i), seed: seed*1_000_003 + uint64(i+1)*7919}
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

	// 终轮留样：final GC 后逐槽复核。
	runtime.GC()
	for _, w := range ws {
		for idx := range w.keep {
			checkCell(&w.keep[idx], w.seed, int64(idx), "final", -1, "keep")
		}
		for idx := range w.keepB {
			if w.keepB[idx] != byteCanary(w.seed, idx) {
				failf("phase=final seed=%d: keep byte canary mismatch idx=%d", w.seed, idx)
			}
		}
		for idx := range w.keepA {
			checkCell(&w.keepA[idx], w.seed, int64(idx), "final", -1, "keepA")
		}
	}

	if s, d := atomic.LoadInt64(&workersStarted), atomic.LoadInt64(&workersDone); s != int64(workers) || d != s {
		failf("phase=final seed=%d: workers started=%d done=%d want=%d", seed, s, d, workers)
	}
	var roundsTotal int64
	for _, w := range ws {
		roundsTotal += w.rounds
		if seconds == 0 && w.rounds != fixed {
			failf("phase=final seed=%d worker=%d: rounds=%d want=%d", seed, w.id, w.rounds, fixed)
		}
	}
	if roundsTotal == 0 {
		failf("phase=final seed=%d: no rounds completed", seed)
	}
	if atomic.LoadInt64(&probes) == 0 {
		failf("phase=final seed=%d: no probes executed", seed)
	}

	ng := waitGoroutines(baseGoroutines, 5*time.Second)
	if ng > baseGoroutines+4 {
		failf("phase=final seed=%d: goroutines baseline=%d after=%d: goroutine leak", seed, baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d probes=%d canary_checks=%d gc_churn=%d num_gc=%d heap_alloc=%d heap_objects=%d goroutines=%d\n",
		roundsTotal, atomic.LoadInt64(&probes), atomic.LoadInt64(&checks), atomic.LoadInt64(&gcCycles),
		m.NumGC, m.HeapAlloc, m.HeapObjects, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
