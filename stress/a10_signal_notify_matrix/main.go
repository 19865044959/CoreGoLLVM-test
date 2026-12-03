// A10: os/signal.Notify 机制矩阵（P1，requires: unix）。
//
// 目标（audit_based_batch #a10，stdlib_surface P1 #4）：打 os/signal 用户级注册链本体——
// runtime 信号路径已有 n06（SIGQUIT 转储）/x08（SIGURG/SIGPROF 洪水）覆盖，但 signal.Notify
// 的"信号 → 用户 channel 投递"机制全库零覆盖。
//
// 形态：`signal.Notify(ch, SIGUSR1, SIGUSR2)`（每 worker 一条通道 + 一条 swap 临时通道，
// 多通道同信号 fan-out 全部都要收）；自进程 `syscall.Kill` 高频发（ack 门控限速防洪：
// 每个 kill 等待全部注册通道的投递收齐才发下一个 → 同类型信号绝不双 pending → 标准信号
// 不 coalesce → 计数精确）。每 worker 各持有指针 canary，GC churn 与显式 GC 穿插在信号
// 处理/投递期间，每次收信号后校验 canary（指针内容跨信号投递 GC 不变）。
//
// 变体（每轮轮换）：base 门控对发 / 中途 Stop+换通道+Reset（先挂新通道再摘旧通道，任一
// 时刻至少一个通道在册，无默认处置窗口）/ Ignore 后不计数再 Notify 恢复 / GC 与投递交错风暴。
//
// 非 unix 平台：直接 ALL PASS（见 sig_other.go）。
package main

import (
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	scenario = "a10_signal_notify_matrix"

	maxWorkers = 8
	maxChans   = maxWorkers + 1 // 末尾为 swap 变体临时通道 ch2
	chBuf      = 64

	pairsBase   = 32 // base/gcstorm 每轮对发数（SIGUSR1+SIGUSR2 各 1 为一对）
	pairsSwap   = 16 // swap 变体每阶段对发数
	pairsIgnore = 16 // ignore 变体忽略期发送数 / 恢复后对发数

	ackBound = 15 * time.Second // 单 kill 投递收齐上限（活锁判定，非墙钟断言）
)

var (
	beats     int64
	gcCycles  int64
	checks    int64
	sent      [2]int64 // 每类型总发送（含忽略期）
	delivered [2]int64 // 每类型 ack 门控发送（注册态下）
	ignored   [2]int64 // 每类型忽略期发送
	recv      [2]int64 // 每类型总投递（全通道合计）
	recvCh    [maxChans][2]int64
	expect    [maxChans][2]int64 // controller 按注册态维护的逐通道期望投递
	regs      [maxChans]bool     // controller 视图：通道注册态

	workersStarted int64
	workersDone    int64
	gSeed          uint64
	nWorkers       int
	chans          [maxChans]chan os.Signal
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
		x = 0x5DEECE66D
	}
	return int64(x)
}

func newNode(seed uint64, id int64) *node {
	return &node{id: id, v: nodeMagic(seed, id)}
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

func checkNode(seed uint64, n *node, phase string, where string) {
	if n == nil {
		failf("phase=%s seed=%d %s: nil *node (信号投递路径 UAF)", phase, seed, where)
	}
	if n.v != nodeMagic(seed, n.id) {
		failf("phase=%s seed=%d %s: canary mismatch id=%d v=%#x want=%#x (信号投递路径 UAF)",
			phase, seed, where, n.id, n.v, nodeMagic(seed, n.id))
	}
	atomic.AddInt64(&checks, 1)
}

type worker struct {
	id     int64
	seed   uint64
	rounds int64
	n      *node // 跨信号投递 GC 保活的 canary
}

func (w *worker) countSignal(s os.Signal, where string) {
	t := -1
	if s == sig1() {
		t = 0
	} else if s == sig2() {
		t = 1
	}
	if t < 0 {
		failf("phase=recv seed=%d %s: unexpected signal %v", gSeed, where, s)
	}
	atomic.AddInt64(&recv[t], 1)
	atomic.AddInt64(&recvCh[w.id][t], 1)
	atomic.AddInt64(&beats, 1)
}

// drainOwn：controller 顺带读自己的通道（非阻塞排空）。
func (w *worker) drainOwn() {
	for {
		select {
		case s := <-chans[0]:
			w.countSignal(s, "ctrl")
			checkNode(w.seed, w.n, "recv", "ctrl")
		default:
			return
		}
	}
}

// killAck：发送一个信号并等全部注册通道的投递收齐（fan-out 全收才 ack）。
func (w *worker) killAck(sig syscall.Signal, t int) {
	fan := 0
	for i := 0; i < maxChans; i++ {
		if regs[i] {
			fan++
		}
	}
	if fan == 0 {
		failf("phase=send seed=%d: no registered channel for %v (会触发默认处置)", gSeed, sig)
	}
	for i := 0; i < maxChans; i++ {
		if regs[i] {
			expect[i][t]++
		}
	}
	sent := atomic.AddInt64(&sent[t], 1)
	deliv := atomic.AddInt64(&delivered[t], 1)
	if err := killSelf(sig); err != nil {
		failf("phase=send seed=%d: kill %v: %v", gSeed, sig, err)
	}
	// 限速防洪 + 精确总账：投递收齐才发下一个（同类型绝不双 pending → 标准信号不 coalesce）。
	// target 按已投递 kill 计（忽略期发送无投递，不计入）。
	target := deliv * int64(fan)
	giveUp := time.Now().Add(ackBound)
	for {
		w.drainOwn()
		if atomic.LoadInt64(&recv[t]) >= target {
			atomic.AddInt64(&beats, 1)
			return
		}
		if time.Now().After(giveUp) {
			failf("phase=send seed=%d: signal %v lost: recv=%d want>=%d sent=%d fanout=%d",
				gSeed, sig, atomic.LoadInt64(&recv[t]), target, sent, fan)
		}
		time.Sleep(time.Millisecond)
	}
}

func (w *worker) sendPairs(n int, phase string) {
	for i := 0; i < n; i++ {
		w.killAck(sig1(), 0)
		w.killAck(sig2(), 1)
	}
	atomic.AddInt64(&beats, 1)
}

type acctSnap struct {
	recv [2]int64
	ch   [maxChans][2]int64
	exp  [maxChans][2]int64
}

func snap() acctSnap {
	var b acctSnap
	for t := 0; t < 2; t++ {
		b.recv[t] = atomic.LoadInt64(&recv[t])
	}
	for i := 0; i < maxChans; i++ {
		for t := 0; t < 2; t++ {
			b.ch[i][t] = atomic.LoadInt64(&recvCh[i][t])
			b.exp[i][t] = expect[i][t]
		}
	}
	return b
}

// assertDeltas：阶段内每通道每类型的投递增量必须精确等于期望（不丢、不重、不串通道）。
func (w *worker) assertDeltas(b acctSnap, phase string) {
	for t := 0; t < 2; t++ {
		for i := 0; i < maxChans; i++ {
			got := atomic.LoadInt64(&recvCh[i][t]) - b.ch[i][t]
			want := expect[i][t] - b.exp[i][t]
			if got != want {
				failf("phase=%s seed=%d: channel=%d sig=%d delta=%d want=%d (投递丢/重/串通道)",
					phase, gSeed, i, t, got, want)
			}
		}
		got := atomic.LoadInt64(&recv[t]) - b.recv[t]
		want := int64(0)
		for i := 0; i < maxChans; i++ {
			want += expect[i][t] - b.exp[i][t]
		}
		if got != want {
			failf("phase=%s seed=%d: sig=%d total delta=%d want=%d (投递丢/重)",
				phase, gSeed, t, got, want)
		}
	}
}

// swapVariant：Notify 中途 Stop/Reset（换 channel）后计数收敛。
// 顺序保证任一时刻至少一个通道在册（先挂新通道再摘旧通道），无默认处置窗口。
func (w *worker) swapVariant(r int64) {
	// A: 挂临时通道 → Stop ch0（ch0 冻结，其余 + ch2 全收）
	b := snap()
	signal.Notify(chans[maxWorkers], sig1(), sig2())
	regs[maxWorkers] = true
	signal.Stop(chans[0])
	regs[0] = false
	w.sendPairs(pairsSwap, "swap.a")
	w.assertDeltas(b, "swap.a")

	// B: 恢复 ch0 → Stop 临时通道（ch2 冻结，ch0.. 全收）
	b = snap()
	signal.Notify(chans[0], sig1(), sig2())
	regs[0] = true
	signal.Stop(chans[maxWorkers])
	regs[maxWorkers] = false
	w.sendPairs(pairsSwap, "swap.b")
	w.assertDeltas(b, "swap.b")

	// C: 收敛复核（全部原通道在册）
	b = snap()
	w.sendPairs(pairsSwap, "swap.c")
	w.assertDeltas(b, "swap.c")
}

// ignoreVariant：Ignore 后不计数（忽略期发送零投递）；Reset 恢复默认处置（期间不发，
// 无终止风险）；Notify 重新武装后计数收敛。
func (w *worker) ignoreVariant(r int64) {
	t := int((r / 2) % 2)
	var sig syscall.Signal
	if t == 0 {
		sig = sig1()
	} else {
		sig = sig2()
	}
	b := snap()
	signal.Ignore(sig)
	// 忽略期发送：Ignored（不投递、不终止进程），限次数防洪
	for i := 0; i < pairsIgnore; i++ {
		atomic.AddInt64(&sent[t], 1)
		atomic.AddInt64(&ignored[t], 1)
		if err := killSelf(sig); err != nil {
			failf("phase=ignore seed=%d: kill %v: %v", gSeed, sig, err)
		}
	}
	w.drainOwn()
	w.assertDeltas(b, "ignore")
	// Reset 语义：撤销 Ignore → 恢复默认处置（此窗口内不发送 → 安全），再 Notify 重新武装
	signal.Reset(sig)
	for i := 0; i < nWorkers; i++ {
		signal.Notify(chans[i], sig)
	}
	w.sendPairs(pairsIgnore, "ignore.restore")
}

// gcStormVariant：GC 在信号处理/投递时频繁（对发 + 每对后显式 GC，含 STW 窗口内投递）。
func (w *worker) gcStormVariant(r int64) {
	for i := 0; i < pairsBase; i++ {
		w.killAck(sig1(), 0)
		w.killAck(sig2(), 1)
		runtime.GC()
		atomic.AddInt64(&beats, 1)
	}
}

func (w *worker) ctrlRound(r int64) {
	switch r % 4 {
	case 0:
		w.sendPairs(pairsBase, "base")
	case 1:
		w.swapVariant(r)
	case 2:
		w.ignoreVariant(r)
	default:
		w.gcStormVariant(r)
	}
}

func (w *worker) run(seconds int, deadline time.Time, fixed int64, stopCh chan struct{}) {
	atomic.AddInt64(&workersStarted, 1)
	defer atomic.AddInt64(&workersDone, 1)

	if w.id == 0 {
		// controller：轮次 = 变体序列 + 门控对发
		defer close(stopCh)
		r := int64(0)
		for {
			if seconds > 0 {
				if time.Now().After(deadline) {
					break
				}
			} else if r >= fixed {
				break
			}
			w.ctrlRound(r)
			w.rounds++
			r++
			atomic.AddInt64(&beats, 1)
		}
		return
	}
	// 读者：持有指针 canary，每收一个信号校验一次（GC 穿插在信号投递期间）
	for {
		select {
		case <-stopCh:
			return
		case s := <-chans[w.id]:
			w.countSignal(s, "reader")
			checkNode(w.seed, w.n, "recv", "reader")
		}
	}
}

// gcChurn：持续分配小垃圾 + 连续 runtime.GC()（GC 穿插在信号处理/投递期间）。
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
	workers := envInt("STRESS_WORKERS", 2, 1, maxWorkers)
	hb := envInt("STRESS_HEARTBEAT", 5, 1, 60)
	seed := envSeed(1)
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", 8, 1, 1000000))
	gSeed = seed
	nWorkers = workers

	if !signalSupported() {
		// 非 unix 平台：os/signal 用户级注册机制不适用，直接 ALL PASS（scenario.md 注明）
		fmt.Printf("scenario=%s phase=skip go=%s goos=%s goarch=%s: os/signal 机制仅 unix；非 unix 直接 ALL PASS\n",
			scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH)
		fmt.Printf("STRESS PASS %s\n", scenario)
		return
	}

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds channels=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed, seconds, workers, fixed, hb,
		workers)

	baseGoroutines := runtime.NumGoroutine()
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)

	for i := 0; i < maxChans; i++ {
		chans[i] = make(chan os.Signal, chBuf)
	}
	// 多通道同信号注册：每个 worker 一条（fan-out 都要收）
	for i := 0; i < workers; i++ {
		signal.Notify(chans[i], sig1(), sig2())
		regs[i] = true
	}

	ws := make([]*worker, workers)
	for i := 0; i < workers; i++ {
		wseed := seed*1_000_003 + uint64(i+1)*7919
		ws[i] = &worker{id: int64(i), seed: wseed, n: newNode(wseed, int64(i)+1)}
	}

	stop := make(chan struct{})
	var aux sync.WaitGroup
	aux.Add(1)
	go gcChurn(stop, &aux)
	aux.Add(1)
	go watchdog(time.Duration(hb)*time.Second, stop, &aux)
	// swap 变体临时通道 ch2 的读者（投递必须进总账）
	ch2w := &worker{id: int64(maxWorkers), seed: seed*1_000_003 + uint64(maxWorkers+1)*7919}
	ch2w.n = newNode(ch2w.seed, int64(maxWorkers)+1)
	aux.Add(1)
	go func() {
		defer aux.Done()
		for {
			select {
			case <-stop:
				return
			case s := <-chans[maxWorkers]:
				ch2w.countSignal(s, "ch2")
				checkNode(ch2w.seed, ch2w.n, "recv", "ch2")
			}
		}
	}()

	var wg sync.WaitGroup
	for _, w := range ws {
		wg.Add(1)
		go func(w *worker) {
			defer wg.Done()
			w.run(seconds, deadline, fixed, stop)
		}(w)
	}
	wg.Wait() // worker 0 在 run() 收尾处 close(stop)
	aux.Wait()

	// 精确总账：每通道每类型投递 == controller 期望（不丢、不重、不串通道）
	for t := 0; t < 2; t++ {
		for i := 0; i < maxChans; i++ {
			if got, want := atomic.LoadInt64(&recvCh[i][t]), expect[i][t]; got != want {
				failf("phase=final seed=%d: channel=%d sig=%d recv=%d want=%d", seed, i, t, got, want)
			}
		}
		wantTotal := int64(0)
		for i := 0; i < maxChans; i++ {
			wantTotal += expect[i][t]
		}
		if got := atomic.LoadInt64(&recv[t]); got != wantTotal {
			failf("phase=final seed=%d: sig=%d total recv=%d want=%d", seed, t, got, wantTotal)
		}
		if s, d, ig := atomic.LoadInt64(&sent[t]), atomic.LoadInt64(&delivered[t]), atomic.LoadInt64(&ignored[t]); s != d+ig {
			failf("phase=final seed=%d: sig=%d sent=%d delivered=%d ignored=%d", seed, t, s, d, ig)
		}
		if d := atomic.LoadInt64(&delivered[t]); d == 0 {
			failf("phase=final seed=%d: sig=%d zero delivered", seed, t)
		}
	}

	if s, d := atomic.LoadInt64(&workersStarted), atomic.LoadInt64(&workersDone); s != int64(workers) || d != s {
		failf("phase=final seed=%d: workers started=%d done=%d want=%d", seed, s, d, workers)
	}
	for _, w := range ws {
		checkNode(w.seed, w.n, "final", "reader-canary")
	}
	checkNode(ch2w.seed, ch2w.n, "final", "ch2-canary")
	if seconds == 0 && ws[0].rounds != fixed {
		failf("phase=final seed=%d: controller rounds=%d want=%d", seed, ws[0].rounds, fixed)
	}

	ng := waitGoroutines(baseGoroutines, 5*time.Second)
	if ng > baseGoroutines+4 {
		failf("phase=final seed=%d: goroutines baseline=%d after=%d: goroutine leak", seed, baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d sent=%d/%d delivered=%d/%d ignored=%d/%d recv=%d/%d canary_checks=%d gc_churn=%d num_gc=%d heap_alloc=%d heap_objects=%d goroutines=%d\n",
		ws[0].rounds, atomic.LoadInt64(&sent[0]), atomic.LoadInt64(&sent[1]),
		atomic.LoadInt64(&delivered[0]), atomic.LoadInt64(&delivered[1]),
		atomic.LoadInt64(&ignored[0]), atomic.LoadInt64(&ignored[1]),
		atomic.LoadInt64(&recv[0]), atomic.LoadInt64(&recv[1]),
		atomic.LoadInt64(&checks), atomic.LoadInt64(&gcCycles), m.NumGC, m.HeapAlloc, m.HeapObjects, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
