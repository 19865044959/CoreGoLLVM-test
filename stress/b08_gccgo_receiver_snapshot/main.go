// B08: defer 方法调用 receiver 快照（P1，covers [L17,L06]）。
//
// 根因（gofrontend 4bdff733，2021-03-16 "copy receiver argument for go/defer of method call"）：
// `defer r.M(k)` 必须在 defer 语句求值期快照 receiver（thunk struct 拷贝）；未拷贝的实现
// 在语句与执行之间 receiver 变量被改写时读到新值（语义错 + 旧对象提前失活被回收）。
// 本场景：r := &bigReceiver{tag: T0}；defer r.Mark(k) → 随后 r = T1 → 函数续跑多轮
// 分配+GC → return 时 defer 执行 → 必须按 T0 receiver 的 tag/p 校验（observ 槽记录）。
//
// 七个子变体（每轮按 seed 轮换，任意连续 7 轮全覆盖）：
//   a 值接收者大 struct（528B ≥ 264B 快照拷贝）：defer rp.Mark(k) → 语句期 *rp 整体拷贝；
//   b 指针接收者：defer rp.MarkP(k) → 语句期指针快照 → 执行在 T0 上；
//   c1 方法表达式值形式：defer bigReceiver.Mark(r0, k) → 语句期拷贝 r0 的值（T0）；
//   c2 方法表达式指针形式：defer (*bigReceiver).MarkP(&r0, k) → 快照 &r0（槽地址）→
//      执行期读当前 r0 = T1（正确语义恰为 T1——与 c1 构成对偶校验）；
//   d1/d2 方法值：mv := rp.Mark / pmv := rp.MarkP → 构造期绑定接收者 → T0；
//   e 值接收者 + 重 GC churn：canary 只经快照副本的 p 字段存活（多轮 GC 后仍有效）。
//
// Mark/MarkP 同时把观察到的 (tag, p.id) 写入 receiver 内的 *obsSlot——执行期读错 receiver
// （未快照 → 读 T1）或快照副本 p 失活（canary 被回收）都会被 post-call 校验命中。
// 官方 Go 1.24.1 恒 PASS；CoreGoLLVM 上任何快照违例/canary 失配/崩溃即命中。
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

const (
	scenario = "b08_gccgo_receiver_snapshot"

	snapValueRecv  = 0 // a：值接收者大 struct（528B 语句期快照拷贝）→ T0
	snapPtrRecv    = 1 // b：指针接收者 → 语句期指针快照 → T0
	snapMethExprV  = 2 // c1：方法表达式值形式 defer bigReceiver.Mark(r0, k) → T0
	snapMethExprP  = 3 // c2：方法表达式指针形式 defer (*bigReceiver).MarkP(&r0, k) → 执行期读当前 r0 → T1
	snapMethValV   = 4 // d1：方法值（值接收者）mv := rp.Mark → T0
	snapMethValP   = 5 // d2：方法值（指针接收者）pmv := rp.MarkP → T0
	snapPtrFieldGC = 6 // e：值接收者 + 重 GC churn：canary 只经快照副本存活 → T0 + canary
	variantN       = 7

	tagYoung int64 = 1
)

type node struct {
	id  int64
	v   uint64
	tag int64
}

// obsSlot：deferred 方法执行期观察到的 (receiver.tag + k, receiver.p.id)。
type obsSlot struct {
	tag int64
	pid int64
}

// bigReceiver：528B（≥264B）值接收者——语句期快照即整结构拷贝；p 为指针字段。
type bigReceiver struct {
	tag  int64
	sum  int64
	p    *node
	obs  *obsSlot
	pad  [61]int64
	tail int64
}

func (b bigReceiver) Mark(k int64) {
	b.obs.tag = b.tag + k
	b.obs.pid = b.p.id
	_ = b.sum + b.tail + b.pad[0]
}

func (b *bigReceiver) MarkP(k int64) {
	b.obs.tag = b.tag + k
	b.obs.pid = b.p.id
	_ = b.sum + b.tail + b.pad[0]
}

type worker struct {
	id   int64
	seed uint64

	youngBase int64

	next   int64
	rounds int64
	checks int64

	seenVariant uint64 // 7 子变体覆盖
}

var (
	beats    int64
	gcCycles int64
	started  int64
	finished int64
	gSeed    uint64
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

func nodeMagic(seed uint64, id int64) uint64 {
	x := seed*0x9E3779B97F4A7C15 + uint64(id)*0xBF58476D1CE4E5B9
	x ^= x >> 30
	x *= 0x94D049BB133111EB
	x ^= x >> 31
	return x | 1
}

func checkNode(w *worker, n *node, wantID, wantTag int64, where string) {
	if n == nil {
		failf("scenario=%s phase=%s worker=%d seed=%d: nil node (want id=%d): UAF/漏扫描",
			scenario, where, w.id, w.seed, wantID)
	}
	if n.id != wantID || n.v != nodeMagic(w.seed, wantID) || n.tag != wantTag {
		failf("scenario=%s phase=%s worker=%d seed=%d: canary id=%d want=%d v=%#x want=%#x tag=%d want=%d (漏扫描/UAF)",
			scenario, where, w.id, w.seed, n.id, wantID, n.v, nodeMagic(w.seed, wantID), n.tag, wantTag)
	}
}

// bodyChurn：普通路径多轮分配 + GC。返回值 = Σ sink[i][0] + r（确定性 36+r）。
//
//go:noinline
func bodyChurn(seed uint64, r int64) int64 {
	sink := make([][]byte, 0, 16)
	for i := 0; i < 8; i++ {
		b := make([]byte, 1024+int(r%5)*128)
		b[0] = byte(i + 1)
		sink = append(sink, b)
	}
	runtime.GC()
	sum := int64(0)
	for i := range sink {
		sum += int64(sink[i][0])
	}
	sink = nil
	runtime.GC()
	_ = seed
	return sum + r
}

// ---------- a：值接收者大 struct（528B 语句期快照拷贝） ----------

//go:noinline
func snapValue(w *worker, r int64, t0, t1 *bigReceiver, k int64) int64 {
	rp := t0
	defer rp.Mark(k) // 值接收者：defer 语句求值期对 *rp 做 528B 快照拷贝（thunk struct）
	rp = t1
	return bodyChurn(w.seed, r)
}

// ---------- b：指针接收者 ----------

//go:noinline
func snapPtr(w *worker, r int64, t0, t1 *bigReceiver, k int64) int64 {
	rp := t0
	defer rp.MarkP(k) // 指针接收者：语句期快照指针值 → 执行在 T0 上
	rp = t1
	return bodyChurn(w.seed, r)
}

// ---------- c1/c2：方法表达式（值形式与指针形式，对偶期望） ----------

//go:noinline
func snapMethExpr(w *worker, r int64, t0v, t1v bigReceiver, k int64, ptrForm bool) int64 {
	r0 := t0v
	if ptrForm {
		defer (*bigReceiver).MarkP(&r0, k) // 快照 &r0（槽地址）→ 执行期读当前 r0 = t1 → T1
	} else {
		defer bigReceiver.Mark(r0, k) // 语句期拷贝 r0 的值（= t0）→ T0
	}
	r0 = t1v
	return bodyChurn(w.seed, r)
}

// ---------- d1/d2：方法值（构造期绑定接收者） ----------

//go:noinline
func snapMethVal(w *worker, r int64, t0, t1 *bigReceiver, k int64, ptrForm bool) int64 {
	rp := t0
	if ptrForm {
		pmv := rp.MarkP // 方法值构造期绑定指针接收者 → T0
		defer pmv(k)
	} else {
		mv := rp.Mark // 方法值：构造期 528B 接收者拷贝绑定 → T0
		defer mv(k)
	}
	rp = t1
	return bodyChurn(w.seed, r)
}

// ---------- e：值接收者 + 重 GC churn：canary 只经快照副本 p 字段存活 ----------

//go:noinline
func snapPtrField(w *worker, r int64, t0, t1 *bigReceiver, k int64) int64 {
	rp := t0
	defer rp.Mark(k) // 快照副本持有 p=canaryA；此后 canaryA 只经快照存活
	rp = t1
	checks := int64(0)
	for i := 0; i < 4; i++ { // 多轮分配+GC：若未快照，t0/canaryA 被回收
		checks += bodyChurn(w.seed, r)
	}
	return checks
}

//go:noinline
func (w *worker) round(r int64) {
	youngBase := w.youngBase + r*4096
	canaryA := &node{id: youngBase, v: nodeMagic(w.seed, youngBase), tag: tagYoung}
	canaryB := &node{id: youngBase + 1, v: nodeMagic(w.seed, youngBase+1), tag: tagYoung}
	obs := &obsSlot{tag: -1, pid: -1}
	k := int64(100 + r%17)
	tagT0 := int64(1000 + r)
	tagT1 := int64(9000 + r)
	t0 := &bigReceiver{tag: tagT0, p: canaryA, obs: obs}
	t1 := &bigReceiver{tag: tagT1, p: canaryB, obs: obs}
	t0v := *t0
	t1v := *t1

	variant := int((uint64(r) + w.seed) % variantN)
	w.seenVariant |= 1 << uint(variant)

	var checks int64
	switch variant {
	case snapValueRecv:
		checks += snapValue(w, r, t0, t1, k)
	case snapPtrRecv:
		checks += snapPtr(w, r, t0, t1, k)
	case snapMethExprV:
		checks += snapMethExpr(w, r, t0v, t1v, k, false)
	case snapMethExprP:
		checks += snapMethExpr(w, r, t0v, t1v, k, true)
	case snapMethValV:
		checks += snapMethVal(w, r, t0, t1, k, false)
	case snapMethValP:
		checks += snapMethVal(w, r, t0, t1, k, true)
	case snapPtrFieldGC:
		checks += snapPtrField(w, r, t0, t1, k)
	}

	// 执行期观察到的 (tag, pid)：除 c2（&r0 槽地址快照 → 读当前 T1）外全部应为 T0。
	// obs 是快照语义探针：deferred 方法在 defer 执行期（对象尚活）读 receiver 的 tag/p，
	// 任何未按语句期快照（读 T1）或快照副本 p 失活（canary 被回收 → 读零/垃圾）即命中。
	// 注意：defer 执行后快照副本随函数返回销毁，canary 随之失根——故不做 post-return
	// canary 重读（那将是测试自身的 UAF），内容校验只经 obs 槽在执行期完成。
	wantTag, wantPID := tagT0+k, canaryA.id
	if variant == snapMethExprP {
		wantTag, wantPID = tagT1+k, canaryB.id
	}
	if obs.tag != wantTag {
		failf("scenario=%s phase=post-call worker=%d round=%d seed=%d variant=%d: defer 执行期观察 tag=%d want=%d (receiver 未按语句期快照)",
			scenario, w.id, r, w.seed, variant, obs.tag, wantTag)
	}
	if obs.pid != wantPID {
		failf("scenario=%s phase=post-call worker=%d round=%d seed=%d variant=%d: defer 执行期观察 pid=%d want=%d (快照副本指针字段失效/canary 被回收)",
			scenario, w.id, r, w.seed, variant, obs.pid, wantPID)
	}
	w.checks += checks + 2
	if r%4 == 0 {
		runtime.GC()
	}
	w.rounds++
	w.next = r + 1
	atomic.AddInt64(&beats, 1)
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
		r++
	}
	runtime.GC()
}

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
				failf("scenario=%s phase=watchdog seed=%d: no worker progress for %s (beats=%d)", scenario, gSeed, time.Since(lastChange), cur)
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
	workers := envInt("STRESS_WORKERS", 4, 1, 32)
	hb := envInt("STRESS_HEARTBEAT", 5, 1, 60)
	seed := envSeed(1)
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", 32, 1, 1000000))
	gSeed = seed

	if unsafe.Sizeof(bigReceiver{}) < 264 {
		failf("scenario=%s phase=preflight seed=%d: bigReceiver size=%d want>=264 (场景自身结构退化)", scenario, seed, unsafe.Sizeof(bigReceiver{}))
	}

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds variants=%d recv_size=%d\n",
		scenario, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0),
		seed, seconds, workers, fixed, hb, variantN, unsafe.Sizeof(bigReceiver{}))

	baseGoroutines := runtime.NumGoroutine()
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	ws := make([]*worker, workers)
	for i := 0; i < workers; i++ {
		ws[i] = &worker{
			id:        int64(i),
			seed:      seed*1_000_003 + uint64(i+1)*7919,
			youngBase: (int64(i) + 1) << 40,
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

	if s, f := atomic.LoadInt64(&started), atomic.LoadInt64(&finished); s != int64(workers) || f != s {
		failf("scenario=%s phase=final seed=%d: started=%d finished=%d workers=%d", scenario, seed, s, f, workers)
	}

	var roundsTotal, checks int64
	for _, w := range ws {
		roundsTotal += w.rounds
		checks += w.checks
		if seconds == 0 && w.next != fixed {
			failf("scenario=%s phase=final seed=%d worker=%d: rounds=%d want=%d", scenario, seed, w.id, w.next, fixed)
		}
		// 固定轮数 >= 7：7 子变体全覆盖。
		if seconds == 0 && fixed >= 7 && w.seenVariant != 0x7F {
			failf("scenario=%s phase=final seed=%d worker=%d: variant coverage=%#x want=0x7F (子变体未全覆盖)", scenario, seed, w.id, w.seenVariant)
		}
	}
	if roundsTotal == 0 {
		failf("scenario=%s phase=final seed=%d: no rounds completed", scenario, seed)
	}

	ng := waitGoroutines(baseGoroutines, 5*time.Second)
	if ng > baseGoroutines+4 {
		failf("scenario=%s phase=final seed=%d: goroutines baseline=%d after=%d: goroutine leak", scenario, seed, baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d checks=%d workers=%d gc_churn=%d heap_alloc=%d heap_objects=%d num_gc=%d goroutines=%d\n",
		roundsTotal, checks, workers, atomic.LoadInt64(&gcCycles), m.HeapAlloc, m.HeapObjects, m.NumGC, ng)
	fmt.Printf("STRESS PASS %s\n", scenario)
}
