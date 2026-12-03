// A03: Go 指针跨 C 调用存活（P1，covers [L09,L18]，requires: [cgo]）。
// 现有 cgo 场景（n07/x07/x08/z06）的参数全是 C 标量；Go 指针参数跨 C 调用、且调用进行中
// 另一个 goroutine 高频 GC 的存活语义零覆盖。C 函数 c_peek 只做瞬时读（不保留、不存 C
// 内存，合法），返回读取的校验值；Go 侧把期望值与"Go 直接读"对照，GC 风暴并发跑。
//
// 变体：
//   a) direct：*node 直传 C（node_t*），指针存活必须靠调用方帧/寄存器（栈图）；
//   b) iface：指针经 interface{} 装箱，cgo 桩的参数是 iface 2 字（itab 字 + 数据字，
//      数据字即 Go 指针）；
//   c) slice：切片指针 (*T)(unsafe.Pointer(&s[0])) + idx + len 传 C；
//   d) noescape：经 #cgo noescape 标注的 C 函数（编译器信任不逃逸——若错误信任则对象
//      可在调用中被回收），无 runtime.KeepAlive 对照；
//   e) keepalive 对照：同一 noescape 调用 + runtime.KeepAlive（必须安全）。
//
// 每个节点经 worker.stash 中转强制堆分配并让局部成为唯一引用；调用前记录期望值，调用
// 期间 gcStorm 并发 runtime.GC()。校验：c_peek 返回值 == Go 直接读的期望值；崩溃即命中。
package main

/*
#cgo noescape c_peek_noescape
#include <stdint.h>

typedef struct {
	int64_t v;
	int64_t id;
	int64_t pad0;
	int64_t pad1;
} node_t;

int64_t c_peek(const node_t *p, int64_t id);
int64_t c_peek_iface(uintptr_t typ, uintptr_t data, int64_t id);
int64_t c_peek_slice(const node_t *p, int64_t idx, int64_t len, int64_t id);
int64_t c_peek_noescape(const node_t *p, int64_t id);
*/
import "C"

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

const (
	scenario   = "a03_cgo_ptrarg_liveness"
	itersPerV  = 64 // 每轮每变体的 C 调用次数
	sliceNodes = 4
)

// node 布局必须与 C 侧 node_t 完全一致（4 个 int64，无填充风险）。
type node struct {
	v    int64
	id   int64
	pad0 int64
	pad1 int64
}

// nodeMagic 由 id 唯一决定 canary。
func nodeMagic(id int64) int64 {
	return int64(uint64(id)*0x9E3779B97F4A7C15 + 0x2545F4914F6CDD1D)
}

var (
	gSeed    uint64
	beats    int64
	gcCycles int64
	started  int64
	finished int64
	peeks    int64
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

type worker struct {
	id    int64
	seed  uint64
	next  int64
	rounds int64
	stash []*node
}

// newNodeFor 构造 canary 节点（pad 由 id 派生，期望值 = v+pad0+pad1）。
func newNodeFor(seed uint64, id int64) *node {
	return &node{
		v:    nodeMagic(id),
		id:   id,
		pad0: id*7 + 3,
		pad1: id*11 + 5,
	}
}

// wantPeek 是 Go 侧直接读的期望校验值（与 C 侧 peek_fields 同构）。
func wantPeek(n *node) int64 {
	return n.v + n.pad0 + n.pad1
}

// stashOut 把节点短暂存进 worker 堆槽再取出：强制堆分配、并让返回的局部成为唯一引用
// （worker.stash 槽位随即清空，制造"对象除调用参数外无引用"的存活压力）。
func (w *worker) stashOut(n *node) *node {
	w.stash = append(w.stash, n)
	got := w.stash[len(w.stash)-1]
	w.stash[len(w.stash)-1] = nil
	return got
}

func (w *worker) idFor(r int64, i int64) int64 {
	return w.id*1_000_000_000 + r*100_000 + i
}

// vDirect: *node 直传 C；调用进行中 gcStorm 并发 GC，存活必须靠调用方栈图。
func (w *worker) vDirect(r int64) {
	seed := w.seed
	for i := int64(0); i < itersPerV; i++ {
		n := w.stashOut(newNodeFor(seed, w.idFor(r, i)))
		want := wantPeek(n) // Go 侧直接读（调用前）
		got := int64(C.c_peek((*C.node_t)(unsafe.Pointer(n)), C.int64_t(n.id)))
		if got != want {
			failf("phase=cgo variant=direct worker=%d round=%d iter=%d seed=%d gomaxprocs=%d: c_peek=%d want=%d (对象在 C 调用期间被回收/破坏)",
				w.id, r, i, gSeed, runtime.GOMAXPROCS(0), got, want)
		}
		runtime.KeepAlive(n)
		atomic.AddInt64(&peeks, 1)
		atomic.AddInt64(&beats, 1)
	}
}

// vIface: 指针经 interface{} 装箱，cgo 桩参数是 iface 2 字（数据字即 Go 指针）。
func (w *worker) vIface(r int64) {
	seed := w.seed
	for i := int64(0); i < itersPerV; i++ {
		n := w.stashOut(newNodeFor(seed, w.idFor(r, i)))
		want := wantPeek(n)
		var box interface{} = n
		words := (*[2]uintptr)(unsafe.Pointer(&box))
		got := int64(C.c_peek_iface(C.uintptr_t(words[0]), C.uintptr_t(words[1]), C.int64_t(n.id)))
		if got != want {
			failf("phase=cgo variant=iface worker=%d round=%d iter=%d seed=%d gomaxprocs=%d: c_peek_iface=%d want=%d",
				w.id, r, i, gSeed, runtime.GOMAXPROCS(0), got, want)
		}
		runtime.KeepAlive(box)
		atomic.AddInt64(&peeks, 1)
		atomic.AddInt64(&beats, 1)
	}
}

// vSlice: 切片指针 (*T)(unsafe.Pointer(&s[0])) + idx + len 传 C。
func (w *worker) vSlice(r int64) {
	seed := w.seed
	for i := int64(0); i < itersPerV; i++ {
		s := make([]node, sliceNodes)
		for k := 0; k < sliceNodes; k++ {
			n := newNodeFor(seed, w.idFor(r, i)+int64(k)*11)
			s[k] = node{v: n.v, id: n.id, pad0: n.pad0, pad1: n.pad1}
		}
		idx := int64(int(i) % sliceNodes)
		want := wantPeek(&s[idx])
		got := int64(C.c_peek_slice((*C.node_t)(unsafe.Pointer(&s[0])),
			C.int64_t(idx), C.int64_t(len(s)), C.int64_t(s[idx].id)))
		if got != want {
			failf("phase=cgo variant=slice worker=%d round=%d iter=%d seed=%d gomaxprocs=%d: c_peek_slice(idx=%d)=%d want=%d",
				w.id, r, i, gSeed, runtime.GOMAXPROCS(0), idx, got, want)
		}
		runtime.KeepAlive(&s[0])
		atomic.AddInt64(&peeks, 1)
		atomic.AddInt64(&beats, 1)
	}
}

// vNoescape: //go:noescape（#cgo noescape）标注的 C 函数，无 runtime.KeepAlive 对照——
// 编译器信任不逃逸，调用期间对象存活完全依赖调用点栈图；错误信任则对象可在调用中被回收。
func (w *worker) vNoescape(r int64) {
	seed := w.seed
	for i := int64(0); i < itersPerV; i++ {
		n := w.stashOut(newNodeFor(seed, w.idFor(r, i)))
		want := wantPeek(n) // Go 侧直接读（调用前）
		got := int64(C.c_peek_noescape((*C.node_t)(unsafe.Pointer(n)), C.int64_t(n.id)))
		if got != want {
			failf("phase=cgo variant=noescape worker=%d round=%d iter=%d seed=%d gomaxprocs=%d: c_peek_noescape=%d want=%d (noescape 被错误信任→调用中回收)",
				w.id, r, i, gSeed, runtime.GOMAXPROCS(0), got, want)
		}
		// 注意：此处有意不调用 runtime.KeepAlive(n)——对照变体。
		atomic.AddInt64(&peeks, 1)
		atomic.AddInt64(&beats, 1)
	}
}

// vKeepalive: 同一 noescape 调用 + runtime.KeepAlive——有 KeepAlive 必须安全。
func (w *worker) vKeepalive(r int64) {
	seed := w.seed
	for i := int64(0); i < itersPerV; i++ {
		n := w.stashOut(newNodeFor(seed, w.idFor(r, i)))
		want := wantPeek(n)
		got := int64(C.c_peek_noescape((*C.node_t)(unsafe.Pointer(n)), C.int64_t(n.id)))
		if got != want {
			failf("phase=cgo variant=keepalive worker=%d round=%d iter=%d seed=%d gomaxprocs=%d: c_peek_noescape=%d want=%d (KeepAlive 未保活?)",
				w.id, r, i, gSeed, runtime.GOMAXPROCS(0), got, want)
		}
		runtime.KeepAlive(n)
		atomic.AddInt64(&peeks, 1)
		atomic.AddInt64(&beats, 1)
	}
}

func (w *worker) round(r int64) {
	// 每轮按 seed 轮转变体顺序，四个变体全跑。
	switch (r + w.id) % 4 {
	case 0:
		w.vDirect(r)
		w.vIface(r)
		w.vSlice(r)
		w.vNoescape(r)
		w.vKeepalive(r)
	case 1:
		w.vIface(r)
		w.vSlice(r)
		w.vNoescape(r)
		w.vKeepalive(r)
		w.vDirect(r)
	case 2:
		w.vSlice(r)
		w.vNoescape(r)
		w.vKeepalive(r)
		w.vDirect(r)
		w.vIface(r)
	default:
		w.vKeepalive(r)
		w.vDirect(r)
		w.vIface(r)
		w.vSlice(r)
		w.vNoescape(r)
	}
	w.rounds++
}

func (w *worker) run(seconds int, deadline time.Time, fixed int64) {
	atomic.AddInt64(&started, 1)
	defer atomic.AddInt64(&finished, 1)
	r := int64(0)
	for {
		if seconds > 0 {
			if !time.Now().Before(deadline) {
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

// gcStorm 与所有 worker 并行，高频显式 GC：制造"GC 扫调用方帧"与"C 读取"的并发窗口。
func gcStorm(stop <-chan struct{}, wg *sync.WaitGroup) {
	defer wg.Done()
	var sink [][]byte
	for {
		select {
		case <-stop:
			return
		default:
		}
		for i := 0; i < 8; i++ {
			b := make([]byte, 1024)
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
				failf("phase=watchdog seed=%d gomaxprocs=%d: no worker progress for %s (beats=%d)",
					gSeed, runtime.GOMAXPROCS(0), time.Since(lastChange), cur)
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

// preflightCgo 先跑一轮全部变体的冒烟（GC 前），cgo 链接/指针规则问题早失败。
func preflightCgo(w *worker) {
	n := newNodeFor(w.seed, -1000)
	want := wantPeek(n)
	got := int64(C.c_peek((*C.node_t)(unsafe.Pointer(n)), C.int64_t(n.id)))
	if got != want {
		failf("phase=preflight seed=%d: c_peek=%d want=%d (cgo 基本路径失败)", gSeed, got, want)
	}
	var box interface{} = n
	words := (*[2]uintptr)(unsafe.Pointer(&box))
	if got := int64(C.c_peek_iface(C.uintptr_t(words[0]), C.uintptr_t(words[1]), C.int64_t(n.id))); got != want {
		failf("phase=preflight seed=%d: c_peek_iface=%d want=%d", gSeed, got, want)
	}
	if got := int64(C.c_peek_noescape((*C.node_t)(unsafe.Pointer(n)), C.int64_t(n.id))); got != want {
		failf("phase=preflight seed=%d: c_peek_noescape=%d want=%d", gSeed, got, want)
	}
	runtime.KeepAlive(n)
}

func main() {
	setupCrashOutput()
	seconds := envInt("STRESS_SECONDS", 60, 0, 86400)
	workers := envInt("STRESS_WORKERS", 4, 1, 32)
	hb := envInt("STRESS_HEARTBEAT", 5, 1, 60)
	seed := envSeed(1)
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", 32, 1, 1000000))
	gSeed = seed

	ws := make([]*worker, workers)
	for i := 0; i < workers; i++ {
		ws[i] = &worker{id: int64(i), seed: seed*1_000_003 + uint64(i+1)*7919}
	}
	preflightCgo(ws[0])
	runtime.GC()
	startBase := runtime.NumGoroutine()

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d heartbeat=%ds fixed_rounds=%d iters_per_variant=%d variants=direct,iface,slice,noescape,keepalive\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed,
		seconds, workers, hb, fixed, itersPerV)

	stop := make(chan struct{})
	var aux sync.WaitGroup
	aux.Add(1)
	go gcStorm(stop, &aux)
	aux.Add(1)
	go watchdog(time.Duration(hb)*time.Second, stop, &aux)

	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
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
	if atomic.LoadInt64(&peeks) == 0 {
		failf("phase=final seed=%d: no c_peek calls performed", seed)
	}

	// quiesce + goroutine 基线。
	ng := waitGoroutines(startBase, 5*time.Second)
	if ng > startBase+8 {
		failf("phase=final seed=%d: goroutine baseline exceeded: final=%d start=%d", seed, ng, startBase)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d c_peeks=%d gc_storm=%d num_gc=%d heap_alloc=%d heap_objects=%d goroutines_start=%d goroutines_final=%d gomaxprocs=%d\n",
		roundsTotal, atomic.LoadInt64(&peeks), atomic.LoadInt64(&gcCycles),
		m.NumGC, m.HeapAlloc, m.HeapObjects, startBase, ng, runtime.GOMAXPROCS(0))
	fmt.Printf("STRESS PASS %s\n", scenario)
}
