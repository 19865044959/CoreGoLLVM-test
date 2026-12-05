// B04: LLVM 层 musttail × DSE 删 byval 拷贝（P1，covers L17/L11）。
//
// 目标：让 gollvm（LLVM 15.x 后端）在「尾调用 wrapper 传 >128B 含指针值」形状下
// 现形（LLVM#56435）：DSE 按「函数尾部死」判断，把写入 byval 临时槽的 memcpy 当
// 死写删除（无视 musttail 实参）→ 尾调用收到垃圾 → 被调者全字段 canary 失配或
// GC 扫到垃圾指针崩溃。官方 Go 为合法程序，必须全绿。
//
// 形态（bigVal = 264B > 128B：16 指针 + 16 字 + seq，全部确定性 canary）：
//   - 方法表达式 T.M(bigVal)：f := consImpl.Consume; f(consImpl{tag}, bv)；
//   - 接口方法 i.M(bigVal)：var ci consumer = consImpl{tag}; ci.Consume(bv)
//     （itab 派发 wrapper 复制接收者后尾调用真实方法，bigVal 经 byval 穿透）；
//   - 方法值 mv(bigVal)：mv := c.Consume; mv(bv)（-fm thunk，musttail 候选）；
//   - 指针 receiver 接口（对照：无接收者拷贝路径）；
//   - 尾调用链 chainA→chainB→…（每层尾位置传 264B）+ forwardWrap 尾位置转发。
//
// 校验：每个 callee 首行 runtime.GC() 后立即读 bigVal 全部 33 个字段（canary）；
// 所有路径返回同一确定性 checksum，调用后 GC 再校验调用方 bv 未被破坏；任何
// 失配/崩溃即命中。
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

const scenario = "b04_llvm_musttail_byval_dse"

const (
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

// bigVal：264B（>128B）含指针值——函数签名大 byval 参数使 wrapper 需要 temp 拷贝。
type bigVal struct {
	a   [bigPtrs]*node
	w   [bigWords]uint64
	seq int64
}

//go:noinline
func fillBig(seed uint64, r int64) bigVal {
	var b bigVal
	for j := 0; j < bigPtrs; j++ {
		b.a[j] = newNode(seed, r*100+int64(j))
	}
	for j := 0; j < bigWords; j++ {
		b.w[j] = wordMagic(seed, r, int64(j))
	}
	b.seq = r
	return b
}

// checkBig：callee 首行 GC + 立即读全部 33 个字段（canary），返回确定性 checksum。
// 若 DSE 删掉了写 byval temp 的 memcpy，这里读到垃圾/陈旧值 → 失配或 GC 崩溃。
//
//go:noinline
func checkBig(seed uint64, b bigVal, where string) int64 {
	runtime.GC() // callee 首行 GC
	atomic.AddInt64(&gcCycles, 1)
	var sum int64
	for j := 0; j < bigPtrs; j++ {
		n := b.a[j]
		if n == nil || n.v != nodeMagic(seed, b.seq*100+int64(j)) {
			failf("phase=%s seed=%d: bigVal.a[%d] canary 失配（DSE 删 byval 拷贝，#56435）", where, seed, j)
		}
		sum += n.v
	}
	for j := 0; j < bigWords; j++ {
		if b.w[j] != wordMagic(seed, b.seq, int64(j)) {
			failf("phase=%s seed=%d: bigVal.w[%d]=%#x want=%#x（DSE 删 byval 拷贝）", where, seed, j, b.w[j], wordMagic(seed, b.seq, int64(j)))
		}
		sum += int64(b.w[j])
	}
	sum += b.seq
	return sum
}

// ---------- 消费者：值/指针 receiver 双实现 ----------

type consumer interface {
	Consume(b bigVal) int64
}

type consImpl struct{ tag int64 }

//go:noinline
func (c consImpl) Consume(b bigVal) int64 {
	runtime.GC() // callee 首行 GC
	atomic.AddInt64(&gcCycles, 1)
	_ = c.tag
	return checkBig(gSeed, b, "consImpl.Consume")
}

type ptrCons struct{ tag int64 }

//go:noinline
func (p *ptrCons) Consume(b bigVal) int64 {
	runtime.GC() // callee 首行 GC
	atomic.AddInt64(&gcCycles, 1)
	if p == nil {
		failf("phase=ptrCons.Consume: nil receiver")
	}
	_ = p.tag
	return checkBig(gSeed, b, "ptrCons.Consume")
}

// ---------- 尾调用链：每层尾位置传 264B（musttail 候选形态） ----------

//go:noinline
func chainA(b bigVal, depth int64) int64 {
	if depth <= 0 {
		return checkBig(gSeed, b, "chainA.leaf")
	}
	return chainB(b, depth-1) // 尾位置：264B byval 穿透
}

//go:noinline
func chainB(b bigVal, depth int64) int64 {
	if depth <= 0 {
		return checkBig(gSeed, b, "chainB.leaf")
	}
	return chainA(b, depth-1)
}

// forwardWrap：尾位置转发 wrapper。
//
//go:noinline
func forwardWrap(b bigVal) int64 {
	return (consImpl{tag: 42}).Consume(b)
}

type worker struct {
	id     int64
	seed   uint64
	rounds int64
	checks int64
}

func (w *worker) round(r int64) {
	bv := fillBig(gSeed, r)                // canary 一律用 gSeed（callee 内部不可见 worker seed）
	want := checkBig(gSeed, bv, "caller.pre") // 期望 checksum + 首轮全字段校验
	f := consImpl.Consume                      // 方法表达式 T.M(bigVal)
	s1 := f(consImpl{tag: r}, bv)
	var ci consumer = consImpl{tag: r} // 接口方法 i.M(bigVal)
	s2 := ci.Consume(bv)
	c := consImpl{tag: r}
	mv := c.Consume // 方法值 mv(bigVal)
	s3 := mv(bv)
	var cp consumer = &ptrCons{tag: r} // 指针 receiver 对照
	s4 := cp.Consume(bv)
	s5 := chainA(bv, r%3+1)   // 尾调用链
	s6 := forwardWrap(bv)     // 尾位置 wrapper
	if s1 != want || s2 != want || s3 != want || s4 != want || s5 != want || s6 != want {
		failf("phase=round seed=%d round=%d: checksum 发散 want=%d s1=%d s2=%d s3=%d s4=%d s5=%d s6=%d（尾调用收到垃圾/别处读到错值）",
			gSeed, r, want, s1, s2, s3, s4, s5, s6)
	}
	runtime.GC() // 调用后 GC
	atomic.AddInt64(&gcCycles, 1)
	if s7 := checkBig(gSeed, bv, "caller.post"); s7 != want {
		failf("phase=round seed=%d round=%d: 调用方 bv 调用后损坏 s7=%d want=%d", gSeed, r, s7, want)
	}
	w.checks += 6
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

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds big_val_bytes=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed, seconds, workers, fixed, hb, bigPtrs*16+bigWords*8+8)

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
	fmt.Printf("metrics: rounds=%d byval_checks=%d gc_in_scenario=%d num_gc=%d heap_alloc=%d heap_objects=%d goroutines=%d\n",
		roundsTotal, checksTotal, atomic.LoadInt64(&gcCycles), m.NumGC, m.HeapAlloc, m.HeapObjects, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
