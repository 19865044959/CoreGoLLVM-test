// B03: LLVM 层 itab load 提升过 lifetime.start（P1，covers L17/L06/L11）。
//
// 目标：让 gollvm（LLVM 15.x 后端）的 LICM「把循环不变量 load（接口 itab/方法表
// 指针）提升出循环并越过槽复用点」现形（LLVM#235544 的 Go 等价形态：无 vtable，
// 但接口值的 itab 字段/数据字是同一类可被提升的 load）。槽复用后读到旧 itab →
// 调用旧实现 → 返回值 magic 错。官方 Go 为合法程序，必须全绿。
//
// 形态：
//   - hoistLoop：循环内 `var i any` / `var s fmt.Stringer` 两个接口局部交替装箱
//     不同实现（implA/implB/implC 三实现轮转，String() 返回含实现的确定性串），
//     每轮两次 s.String() + any 拆箱回读，全部与本轮期望逐字比对；循环内每 N 轮
//     noinline GC；i==0 时先读 nil（首轮空槽）；
//   - splitLoop：循环内两个不重叠接口局部（s/t 相邻生命周期 + 中间 GC 边界），
//     槽复用后旧 itab 被读 → 调错方法的经典形状；
//   - bigLoop：接口方法返回大值（bigRes 264B > 128B，16 指针 + 16 字 + seq），
//     A/B 双实现内容可区分（w 字 +1、seq 偏移），全字段 canary 校验。
//
// 校验：每轮 `返回值 == 本轮实现期望`；任何失配/崩溃（itab 为 nil 或损坏 → 间接
// 调用崩溃）即命中。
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

const scenario = "b03_llvm_itab_load_hoist"

const (
	innerN   = 8
	bigPtrs  = 16
	bigWords = 16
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

func wordMagic(seed uint64, tag, j int64) uint64 {
	x := seed + uint64(tag)*0x9E3779B97F4A7C15 + uint64(j)*0xBF58476D1CE4E5B9
	x ^= x >> 33
	x *= 0xff51afd7ed558ccd
	x ^= x >> 33
	if x == 0 {
		x = 0xDEAD
	}
	return x
}

// ---------- 接口实现：三种实现，String() 返回可区分实现与 tag 的确定性串 ----------

type implA struct{ tag int64 }
type implB struct{ tag int64 }
type implC struct{ tag int64 }

//go:noinline
func (a implA) String() string { return fmt.Sprintf("implA:%d", a.tag) }

//go:noinline
func (b implB) String() string { return fmt.Sprintf("implB:%d", b.tag) }

//go:noinline
func (c implC) String() string { return fmt.Sprintf("implC:%d", c.tag) }

func implName(impl int64) string {
	switch impl {
	case 0:
		return "implA"
	case 1:
		return "implB"
	default:
		return "implC"
	}
}

func wantStr(impl, r, i int64) string {
	return fmt.Sprintf("%s:%d", implName(impl), r*1000+i)
}

//go:noinline
func makeStr(impl, r, i int64) fmt.Stringer {
	switch impl {
	case 0:
		return implA{tag: r*1000 + i}
	case 1:
		return implB{tag: r*1000 + i}
	default:
		return implC{tag: r*1000 + i}
	}
}

//go:noinline
func anyString(v any) string {
	switch t := v.(type) {
	case implA:
		return t.String()
	case implB:
		return t.String()
	case implC:
		return t.String()
	default:
		failf("phase=anyString seed=%d: 意外类型 %T（itab/数据字损坏）", gSeed, v)
		return ""
	}
}

//go:noinline
func gcNoinline() {
	runtime.GC()
	atomic.AddInt64(&gcCycles, 1)
}

// hoistLoop：循环内两个接口局部交替装箱，每轮两次 s.String() + any 拆箱，
// 全部与本轮实现期望逐字比对；i==0 首轮空槽先读 nil。
//
//go:noinline
func hoistLoop(seed uint64, r int64) int64 {
	var checks int64
	for i := int64(0); i < innerN; i++ {
		var i2 any
		var s fmt.Stringer
		if i == 0 {
			// 首轮空槽：新声明的接口局部必须为 nil
			if s != nil || i2 != nil {
				failf("phase=hoistLoop seed=%d round=%d: 新接口局部非 nil（槽未清零/旧 itab 残留）", seed, r)
			}
		}
		impl := (r + i) % 3
		s = makeStr(impl, r, i)
		i2 = makeStr((impl+1)%3, r, i) // 相邻槽装另一实现（两个不同 itab 并存）
		want := wantStr(impl, r, i)
		if got := s.String(); got != want {
			failf("phase=hoistLoop seed=%d round=%d i=%d impl=%d: s.String()=%q want=%q（itab load 提升过槽复用点读旧实现，#235544）", seed, r, i, impl, got, want)
		}
		if got := anyString(i2); got != wantStr((impl+1)%3, r, i) {
			failf("phase=hoistLoop/any seed=%d round=%d i=%d: any 拆箱结果=%q want=%q（数据字/itab 错位）", seed, r, i, got, wantStr((impl+1)%3, r, i))
		}
		// 第二次调用：第二个 itab load（更易被提升复用）
		if got := s.String(); got != want {
			failf("phase=hoistLoop/second seed=%d round=%d i=%d: 第二次 s.String()=%q want=%q（itab load 提升读旧实现）", seed, r, i, got, want)
		}
		if i%4 == 3 {
			gcNoinline() // 循环内每 N 轮 noinline GC
		}
		checks += 3
	}
	return checks
}

// splitLoop：循环内两个不重叠接口局部（s/t 相邻生命周期 + 中间 GC 边界）——
// 槽复用后旧 itab 被读 → 调错方法的经典形状。
//
//go:noinline
func splitLoop(seed uint64, r int64) int64 {
	var checks int64
	for i := int64(0); i < 6; i++ {
		{
			var s fmt.Stringer
			s = makeStr((r+i)%3, r, i)
			if got := s.String(); got != wantStr((r+i)%3, r, i) {
				failf("phase=splitLoop/s seed=%d round=%d i=%d: got=%q want=%q（旧 itab 被读）", seed, r, i, got, wantStr((r+i)%3, r, i))
			}
		}
		runtime.GC()
		atomic.AddInt64(&gcCycles, 1)
		{
			var t fmt.Stringer
			t = makeStr((r+i+1)%3, r, i)
			if got := t.String(); got != wantStr((r+i+1)%3, r, i) {
				failf("phase=splitLoop/t seed=%d round=%d i=%d: got=%q want=%q（槽复用后读旧 itab）", seed, r, i, got, wantStr((r+i+1)%3, r, i))
			}
		}
		checks += 2
	}
	return checks
}

// ---------- 大值返回变体：接口方法返回 >128B（264B） ----------

type bigRes struct {
	a   [bigPtrs]*node
	w   [bigWords]uint64
	seq int64
}

type bigGetter interface {
	Get() bigRes
}

type bigA struct{ tag int64 }
type bigB struct{ tag int64 }

//go:noinline
func (b bigA) Get() bigRes {
	var res bigRes
	for j := 0; j < bigPtrs; j++ {
		res.a[j] = newNode(gSeed, b.tag*100+int64(j))
	}
	for j := 0; j < bigWords; j++ {
		res.w[j] = wordMagic(gSeed, b.tag, int64(j))
	}
	res.seq = b.tag
	return res
}

//go:noinline
func (b bigB) Get() bigRes {
	var res bigRes
	for j := 0; j < bigPtrs; j++ {
		res.a[j] = newNode(gSeed, b.tag*100+int64(j))
	}
	for j := 0; j < bigWords; j++ {
		res.w[j] = wordMagic(gSeed, b.tag, int64(j)) + 1 // 实现可区分：内容差
	}
	res.seq = b.tag + 1_000_000_000
	return res
}

// checkBigRes：全字段 canary 校验（首行 GC）。
//
//go:noinline
func checkBigRes(seed uint64, res bigRes, wantTag, impl int64, where string) {
	runtime.GC()
	atomic.AddInt64(&gcCycles, 1)
	for j := 0; j < bigPtrs; j++ {
		n := res.a[j]
		if n == nil || n.v != nodeMagic(seed, wantTag*100+int64(j)) {
			failf("phase=%s seed=%d: bigRes.a[%d] canary 失配（大值返回槽/接口派发错）", where, seed, j)
		}
	}
	for j := 0; j < bigWords; j++ {
		want := wordMagic(seed, wantTag, int64(j))
		if impl == 1 {
			want++
		}
		if res.w[j] != want {
			failf("phase=%s seed=%d: bigRes.w[%d]=%#x want=%#x（调错实现/槽复用读旧 itab）", where, seed, j, res.w[j], want)
		}
	}
	wantSeq := wantTag
	if impl == 1 {
		wantSeq = wantTag + 1_000_000_000
	}
	if res.seq != wantSeq {
		failf("phase=%s seed=%d: bigRes.seq=%d want=%d（调错实现）", where, seed, res.seq, wantSeq)
	}
}

//go:noinline
func bigLoop(seed uint64, r int64) int64 {
	var checks int64
	for i := int64(0); i < 4; i++ {
		var g bigGetter
		impl := (r + i) % 2
		if impl == 0 {
			g = bigA{tag: r*100 + i}
		} else {
			g = bigB{tag: r*100 + i}
		}
		res := g.Get()
		checkBigRes(seed, res, r*100+i, impl, "bigLoop")
		checks++
	}
	return checks
}

type worker struct {
	id     int64
	seed   uint64
	rounds int64
	checks int64
}

func (w *worker) round(r int64) {
	var c int64
	c += hoistLoop(w.seed, r)
	c += splitLoop(w.seed, r)
	c += bigLoop(gSeed, r) // 大值路径的 canary 一律用 gSeed（接口方法内部不可见 worker seed）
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

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds inner=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed, seconds, workers, fixed, hb, innerN)

	baseGoroutines := runtime.NumGoroutine()
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	ws := make([]*worker, workers)
	for i := 0; i < workers; i++ {
		ws[i] = &worker{
			id:   int64(i),
			seed: seed*1_000_003 + uint64(i+1)*7919,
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

	var roundsTotal, checksTotal int64
	for _, w := range ws {
		roundsTotal += w.rounds
		checksTotal += w.checks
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
	fmt.Printf("metrics: rounds=%d dispatch_checks=%d gc_in_scenario=%d num_gc=%d heap_alloc=%d heap_objects=%d goroutines=%d\n",
		roundsTotal, checksTotal, atomic.LoadInt64(&gcCycles), m.NumGC, m.HeapAlloc, m.HeapObjects, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
