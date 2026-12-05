// B02: LLVM 层 DSE 删活存 × goto/lifetime（P0，covers L17/L11）。
//
// 目标：让 gollvm（LLVM 15.x 后端）在「goto 回跳 + 取址存全局」形状下提前放置
// lifetime.end、DSE 把仍会被读的写入当死存删除（LLVM#241287：标签早于首个
// cleanup 时前端漏记标签；LLVM#99887：lifetime.end 后经全局指针仍读该槽）——
// 被删写之后经全局地址读回 → canary 失配。官方 Go 为合法程序，必须全绿。
//
// 形态（每 worker 独立的 gArr 扮演“全局”，每轮覆盖）：
//   - gotoBackLoop：`back: { var arr [8]*node; 部分填充; gArr=&arr[0]; noinline GC;
//     经 gArr 读回校验; if !done { goto back } }`——标签回跳使同一栈对象多轮写入；
//     最后一轮全量重写 + 函数尾再校验（arr 仍活）；
//   - gotoFill：fillPartial（noinline）填充 + 同样的 goto 回跳/全局读形状；
//   - switchFall：arr 声明在回跳点之前，switch+fallthrough 链每轮多轮重叠写入 +
//     goto 回跳 + 尾校验（同一栈对象生命周期覆盖整个循环）；
//   - gotoDefer：defer 按值快照读 arr（cleanup 写之前），函数体内经全局地址读回校验。
//
// 官方 Go 合法性的两个关键（缺一不可）：
//   1. keep 根锚：arr 的地址以 uintptr 形式“逃逸”，官方 Go 编译器看不见经 gArr
//      的读，因此每轮 keep[j]=arr[j] 且在 GC 后读取 keep，保持节点可达；
//   2. pinStack+warmStack：把 worker 栈稳定在 512KB 档且 live 用量 ≈200KB（介于
//      1/4 与 3/4 之间）——shrinkstack 的阈值（用量 < 栈/4）不满足 → 不收缩；
//      余量 >300KB → 场景调用链（最深 ≈40KB）不触发 morestack → 不增长。栈不移动，
//      gArr 里的 uintptr 才保持有效。
// 经 gArr 的读校验槽内容本身——DSE 删写 → 槽内容陈旧/零值 → 失配。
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

const scenario = "b02_llvm_dse_lifetime_goto"

const (
	arrN    = 8
	gotoK   = 8
	fillK   = 6
	switchK = 6

	pinDepth  = 96 // 常驻帧深度 ≈200KB live：介于 栈/4 与 3/4 之间
	warmDepth = 2  // 2×64KB 临时帧：把栈撑到 512KB 档（随后退栈）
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

// readArr：uintptr→指针往返 + 读取。按 z02/w10 惯例：-race 默认开启的 checkptr
// 无法追踪跨函数 uintptr 的分配基址，会误报，故关闭插桩。
//
//go:nocheckptr
//go:noinline
func readArr(u uintptr) *[arrN]*node {
	if u == 0 {
		return nil
	}
	return (*[arrN]*node)(unsafe.Pointer(u))
}

//go:noinline
func gcNoinline() {
	runtime.GC()
	atomic.AddInt64(&gcCycles, 1)
}

// fillPartial：noinline 写入路径（DSE 删活存的外围形态）。
//
//go:noinline
func fillPartial(seed uint64, arr *[arrN]*node, r int64, n int) {
	base := r*100000 + 40000 + int64(n)*arrN
	for j := 0; j < arrN; j++ {
		arr[j] = newNode(seed, base+int64(j))
	}
}

// warmStack：临时大帧把栈撑到 512KB 档（随后退栈）。
//
//go:noinline
func warmStack(depth int) {
	var big [65536]byte
	big[len(big)-1] = byte(depth)
	if depth > 0 {
		warmStack(depth - 1)
	}
}

// pinStack：深递归常驻帧 + warmStack 把 worker 栈稳定在 512KB 档（live ≈200KB
// 介于 1/4 与 3/4 之间）：shrinkstack 阈值（用量 < 栈/4）不满足 → 不收缩；余量
// >300KB → 场景调用链不再触发 morestack → 不增长。栈不移动，跨调用持栈地址的
// uintptr 才有效（官方 Go 合法性）。
//
//go:noinline
func pinStack(depth int, fn func()) {
	var pad [2048]byte
	pad[0] = byte(depth)
	if depth > 0 {
		pinStack(depth-1, fn)
		return
	}
	warmStack(warmDepth)
	fn()
}

type worker struct {
	id     int64
	seed   uint64
	gArr   uintptr // “全局”持有 &arr[0]（每轮覆盖；按 worker 隔离避免 -race 竞争）
	rounds int64
	checks int64
}

// gotoBackLoop：label 在声明块之前 + 向后 goto 重入块（合法形态：标签在块外、
// 块内声明）。每轮部分填充（奇偶交替），未写槽必须保持 nil。
//
//go:noinline
func (w *worker) gotoBackLoop(r int64) int64 {
	n := 0
	var checks int64
back: {
		var arr [arrN]*node
		var keep [arrN]*node // 根锚：官方 Go 上经 uintptr 读前节点仍被扫描存活
		for j := 0; j < arrN; j++ {
			if (j^n)&1 == 0 {
				arr[j] = newNode(w.seed, r*100000+int64(n)*arrN+int64(j))
			}
		}
		for j := 0; j < arrN; j++ {
			keep[j] = arr[j]
		}
		w.gArr = uintptr(unsafe.Pointer(&arr[0])) // 取址存“全局”（每轮覆盖）
		gcNoinline()
		p := readArr(w.gArr)
		if p == nil {
			failf("phase=gotoBackLoop seed=%d round=%d iter=%d: 经全局地址读失败（gArr==0）", w.seed, r, n)
		}
		for j := 0; j < arrN; j++ {
			if (j^n)&1 == 0 {
				if p[j] == nil || p[j].v != nodeMagic(w.seed, r*100000+int64(n)*arrN+int64(j)) {
					failf("phase=gotoBackLoop seed=%d round=%d iter=%d j=%d: canary 失配（DSE 删活存/陈旧槽，#241287/#99887）", w.seed, r, n, j)
				}
			} else if p[j] != nil {
				failf("phase=gotoBackLoop seed=%d round=%d iter=%d j=%d: 未写槽非 nil（零化/槽复用错误）", w.seed, r, n, j)
			}
		}
		if keep[0] != nil && keep[0].v != nodeMagic(w.seed, r*100000+int64(n)*arrN) {
			failf("phase=gotoBackLoop/root seed=%d round=%d iter=%d: 根锚 canary 失配", w.seed, r, n)
		}
		checks++
		n++
		if n < gotoK {
			goto back
		}
		// 最后一轮：全量重写 + 函数尾再校验（arr 仍活）
		for j := 0; j < arrN; j++ {
			arr[j] = newNode(w.seed, r*100000+1000+int64(j))
			keep[j] = arr[j]
		}
		gcNoinline()
		p = readArr(w.gArr)
		for j := 0; j < arrN; j++ {
			if p[j] == nil || p[j].v != nodeMagic(w.seed, r*100000+1000+int64(j)) {
				failf("phase=gotoBackLoop/tail seed=%d round=%d j=%d: 尾校验 canary 失配（DSE 删活存）", w.seed, r, j)
			}
		}
		if keep[0] == nil || keep[0].v != nodeMagic(w.seed, r*100000+1000) {
			failf("phase=gotoBackLoop/tail-root seed=%d round=%d: 根锚 canary 失配", w.seed, r)
		}
	}
	return checks
}

// gotoFill：fillPartial（noinline）写入 + goto 回跳/全局读形状。
//
//go:noinline
func (w *worker) gotoFill(r int64) int64 {
	n := 0
	var checks int64
back2: {
		var arr [arrN]*node
		var keep [arrN]*node
		fillPartial(w.seed, &arr, r, n)
		for j := 0; j < arrN; j++ {
			keep[j] = arr[j]
		}
		w.gArr = uintptr(unsafe.Pointer(&arr[0]))
		gcNoinline()
		p := readArr(w.gArr)
		for j := 0; j < arrN; j++ {
			if p[j] == nil || p[j].v != nodeMagic(w.seed, r*100000+40000+int64(n)*arrN+int64(j)) {
				failf("phase=gotoFill seed=%d round=%d iter=%d j=%d: canary 失配（DSE 删活存）", w.seed, r, n, j)
			}
		}
		if keep[0] == nil || keep[0].v != nodeMagic(w.seed, r*100000+40000+int64(n)*arrN) {
			failf("phase=gotoFill/root seed=%d round=%d iter=%d: 根锚 canary 失配", w.seed, r, n)
		}
		checks++
		n++
		if n < fillK {
			goto back2
		}
	}
	return checks
}

// switchFall：arr 声明在回跳点之前——同一栈对象多轮重叠写入（生命周期覆盖整个
// 循环）；switch+fallthrough 链每轮写全部槽位，goto 回跳 + 函数尾再校验。
//
//go:noinline
func (w *worker) switchFall(r int64) int64 {
	var arr [arrN]*node
	var keep [arrN]*node
	n := 0
	var checks int64
sw: switch n & 1 {
	case 0:
		arr[0] = newNode(w.seed, r*100000+20000+int64(n)*arrN+0)
		arr[1] = newNode(w.seed, r*100000+20000+int64(n)*arrN+1)
		fallthrough
	case 1:
		// 每轮（含 fallthrough 路径）全量写 8 槽：多轮重叠写入 + 校验全量
		for j := 0; j < arrN; j++ {
			arr[j] = newNode(w.seed, r*100000+20000+int64(n)*arrN+int64(j))
		}
		for j := 0; j < arrN; j++ {
			keep[j] = arr[j]
		}
		w.gArr = uintptr(unsafe.Pointer(&arr[0]))
		gcNoinline()
		p := readArr(w.gArr)
		for j := 0; j < arrN; j++ {
			if p[j] == nil || p[j].v != nodeMagic(w.seed, r*100000+20000+int64(n)*arrN+int64(j)) {
				failf("phase=switchFall seed=%d round=%d iter=%d j=%d: canary 失配（DSE 删活存）", w.seed, r, n, j)
			}
		}
		if keep[0] == nil || keep[0].v != nodeMagic(w.seed, r*100000+20000+int64(n)*arrN) {
			failf("phase=switchFall/root seed=%d round=%d iter=%d: 根锚 canary 失配", w.seed, r, n)
		}
		checks++
		n++
		if n < switchK {
			goto sw
		}
	}
	// 函数尾再校验（arr 仍活）
	gcNoinline()
	p := readArr(w.gArr)
	for j := 0; j < arrN; j++ {
		if p[j] == nil || p[j].v != nodeMagic(w.seed, r*100000+20000+int64(switchK-1)*arrN+int64(j)) {
			failf("phase=switchFall/tail seed=%d round=%d j=%d: 尾校验 canary 失配", w.seed, r, j)
		}
	}
	if keep[0] == nil || keep[0].v != nodeMagic(w.seed, r*100000+20000+int64(switchK-1)*arrN) {
		failf("phase=switchFall/tail-root seed=%d round=%d: 根锚 canary 失配", w.seed, r)
	}
	return checks
}

// gotoDefer：defer 中按值快照读 arr（defer 记录根住节点，官方 Go 合法），读完才
// 做 cleanup 写；函数体内经全局地址读回校验。
//
//go:noinline
func (w *worker) gotoDefer(r int64) int64 {
	var arr [arrN]*node
	var keep [arrN]*node
	for j := 0; j < arrN; j++ {
		arr[j] = newNode(w.seed, r*100000+30000+int64(j))
		keep[j] = arr[j]
	}
	defer func(copied [arrN]*node) {
		for j := 0; j < arrN; j++ {
			if copied[j] == nil || copied[j].v != nodeMagic(w.seed, r*100000+30000+int64(j)) {
				failf("phase=gotoDefer/defer seed=%d round=%d j=%d: defer 读 canary 失配", w.seed, r, j)
			}
		}
		w.gArr = 0 // cleanup 写（读完之后）
	}(arr)
	w.gArr = uintptr(unsafe.Pointer(&arr[0]))
	gcNoinline()
	p := readArr(w.gArr)
	for j := 0; j < arrN; j++ {
		if p[j] == nil || p[j].v != nodeMagic(w.seed, r*100000+30000+int64(j)) {
			failf("phase=gotoDefer/body seed=%d round=%d j=%d: 体内经全局读 canary 失配（DSE 删活存）", w.seed, r, j)
		}
	}
	if keep[0] == nil || keep[0].v != nodeMagic(w.seed, r*100000+30000) {
		failf("phase=gotoDefer/root seed=%d round=%d: 根锚 canary 失配", w.seed, r)
	}
	return 1
}

func (w *worker) round(r int64) {
	var c int64
	c += w.gotoBackLoop(r)
	c += w.gotoFill(r)
	c += w.switchFall(r)
	c += w.gotoDefer(r)
	w.checks += c
	w.rounds++
}

func (w *worker) run(seconds int, deadline time.Time, fixed int64) {
	atomic.AddInt64(&started, 1)
	defer atomic.AddInt64(&finished, 1)
	pinStack(pinDepth, func() {
		r := int64(0)
		for {
			if seconds > 0 {
				if time.Now().After(deadline) {
					return
				}
			} else if r >= fixed {
				return
			}
			w.round(r)
			atomic.AddInt64(&beats, 1)
			r++
		}
	})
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

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds arr_n=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed, seconds, workers, fixed, hb, arrN)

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
	fmt.Printf("metrics: rounds=%d goto_iters=%d gc_in_scenario=%d num_gc=%d heap_alloc=%d heap_objects=%d goroutines=%d\n",
		roundsTotal, checksTotal, atomic.LoadInt64(&gcCycles), m.NumGC, m.HeapAlloc, m.HeapObjects, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
