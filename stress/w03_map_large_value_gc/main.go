// W03: map[int64]BigVal 大值类型（>128B、指针位分散）的桶扩容搬移、桶扫描与写屏障。
// 每个 worker 独占一张 map（分片、无锁）：增长到 STRESS_MAP_MAX（默认 1<<18）触发多次
// 桶扩容 typedmemmove；值按值拷贝进桶 + 写屏障；插入后立即抽样读回。
// 阶段：增长 -> map range 抽样 + GC -> 删除一半 -> 用本轮新分配的 young 对象重插 -> GC ->
// 全量 range 每 97 项校验（a/b 指针、string、pad、sl slice header 与元素）。
// 重插的 young 对象只能经 map 桶里的值（含 slice backing）存活，GC 后校验即写屏障/桶扫描探针。
package main

import (
	"fmt"
	"os"
	"reflect"
	"runtime"
	"runtime/debug"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const (
	scenarioName = "w03_map_large_value_gc"

	tagOld   = int64(1)
	tagYoung = int64(2)

	oldSlabN   = int64(4096)
	youngSlabN = int64(2048)
	slicePoolN = int64(256)
	checkEvery = 97
)

// node 是 BigVal 指针字段指向的叶子对象；v 是确定性 canary，UAF/漏标时失配。
type node struct {
	id  int64
	v   uint64
	tag int64
}

// BigVal 必须 >128B，且指针位置分散（a/b/sl），迫使 runtime 走大值桶位图/gcprog/typedmemmove。
type BigVal struct {
	a   [4]*node
	s   string
	b   [4]*node
	pad [8]uint64
	sl  []*node
}

// poolDesc 描述一组节点的 ID 布局；校验只看期望 ID/canary，不持有 young 池指针。
type poolDesc struct {
	base   int64
	n      int64
	tag    int64
	slMul  int64
	slJMul int64
	slAdd  int64
}

// nodePool 是构造期使用的实际节点/slice 池。
type nodePool struct {
	meta   poolDesc
	nodes  []*node
	slices [][]*node
}

type worker struct {
	id      int64
	seed    uint64
	mapMax  int64
	oldBase int64

	oldNodes  []*node
	oldPool   *nodePool
	youngBase int64 // 每轮 young 节点 ID 基址再叠加 round*4096

	m          map[int64]BigVal
	youngDesc  poolDesc
	youngValid bool

	next    int64
	rounds  int64
	inserts int64
	deletes int64
	checks  int64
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

func padWord(seed uint64, k, j int64) uint64 {
	x := seed ^ (uint64(k) * 0x9E3779B97F4A7C15) ^ (uint64(j+1) * 0xBF58476D1CE4E5B9)
	return x*0x94D049BB133111EB + 1
}

func valString(k, tag int64) string {
	c := "o"
	if tag == tagYoung {
		c = "y"
	}
	return "w03:" + c + ":" + strconv.FormatInt(k, 10)
}

func (w *worker) build() {
	w.oldNodes = make([]*node, oldSlabN)
	for i := int64(0); i < oldSlabN; i++ {
		id := w.oldBase + i
		w.oldNodes[i] = &node{id: id, v: nodeMagic(w.seed, id), tag: tagOld}
	}
	slices := make([][]*node, slicePoolN)
	for i := int64(0); i < slicePoolN; i++ {
		s := make([]*node, 3)
		for j := int64(0); j < 3; j++ {
			s[j] = w.oldNodes[(i*13+j*31)%oldSlabN]
		}
		slices[i] = s
	}
	w.oldPool = &nodePool{
		meta:   poolDesc{base: w.oldBase, n: oldSlabN, tag: tagOld, slMul: 13, slJMul: 31, slAdd: 0},
		nodes:  w.oldNodes,
		slices: slices,
	}
}

func (w *worker) newYoungPool(r int64) *nodePool {
	base := w.youngBase + r*4096
	nodes := make([]*node, youngSlabN)
	for i := int64(0); i < youngSlabN; i++ {
		id := base + i
		nodes[i] = &node{id: id, v: nodeMagic(w.seed, id), tag: tagYoung}
	}
	slices := make([][]*node, slicePoolN)
	for i := int64(0); i < slicePoolN; i++ {
		s := make([]*node, 3)
		for j := int64(0); j < 3; j++ {
			s[j] = nodes[(i*29+j*149+3)%youngSlabN]
		}
		slices[i] = s
	}
	return &nodePool{
		meta:   poolDesc{base: base, n: youngSlabN, tag: tagYoung, slMul: 29, slJMul: 149, slAdd: 3},
		nodes:  nodes,
		slices: slices,
	}
}

func (w *worker) makeVal(k int64, p *nodePool) BigVal {
	var v BigVal
	for j := int64(0); j < 4; j++ {
		v.a[j] = p.nodes[(k*131+j*977+7)%p.meta.n]
		v.b[j] = p.nodes[(k*197+j*613+11)%p.meta.n]
	}
	v.s = valString(k, p.meta.tag)
	for j := int64(0); j < 8; j++ {
		v.pad[j] = padWord(w.seed, k, j)
	}
	v.sl = p.slices[k%slicePoolN]
	return v
}

func (w *worker) checkNode(n *node, wantID, wantTag int64, phase string, r, k int64, where string) {
	if n == nil {
		failf("scenario=%s phase=%s worker=%d round=%d seed=%d key=%d %s: nil *node (漏标/UAF)", scenarioName, phase, w.id, r, w.seed, k, where)
	}
	if n.id != wantID || n.v != nodeMagic(w.seed, wantID) || n.tag != wantTag {
		failf("scenario=%s phase=%s worker=%d round=%d seed=%d key=%d %s: canary mismatch id=%d want=%d v=%#x want=%#x tag=%d want=%d (漏标/UAF)",
			scenarioName, phase, w.id, r, w.seed, k, where, n.id, wantID, n.v, nodeMagic(w.seed, wantID), n.tag, wantTag)
	}
}

// checkVal 校验一个从 map 桶按值拷出的 BigVal 的全部字段。
func (w *worker) checkVal(v BigVal, k int64, p poolDesc, phase string, r int64, where string) {
	for j := int64(0); j < 4; j++ {
		w.checkNode(v.a[j], p.base+(k*131+j*977+7)%p.n, p.tag, phase, r, k, where+".a")
		w.checkNode(v.b[j], p.base+(k*197+j*613+11)%p.n, p.tag, phase, r, k, where+".b")
	}
	if want := valString(k, p.tag); v.s != want {
		failf("scenario=%s phase=%s worker=%d round=%d seed=%d key=%d %s: string canary %q want %q",
			scenarioName, phase, w.id, r, w.seed, k, where, v.s, want)
	}
	for j := int64(0); j < 8; j++ {
		if want := padWord(w.seed, k, j); v.pad[j] != want {
			failf("scenario=%s phase=%s worker=%d round=%d seed=%d key=%d %s: pad[%d]=%#x want=%#x",
				scenarioName, phase, w.id, r, w.seed, k, where, j, v.pad[j], want)
		}
	}
	if len(v.sl) != 3 {
		failf("scenario=%s phase=%s worker=%d round=%d seed=%d key=%d %s: slice len=%d want=3 (桶内 slice header 扫描)",
			scenarioName, phase, w.id, r, w.seed, k, where, len(v.sl))
	}
	si := k % slicePoolN
	for j := int64(0); j < 3; j++ {
		w.checkNode(v.sl[j], p.base+(si*p.slMul+j*p.slJMul+p.slAdd)%p.n, p.tag, phase, r, k, where+".sl")
	}
	w.checks++
}

func (w *worker) grow() {
	w.m = make(map[int64]BigVal, int(w.mapMax))
	for k := int64(0); k < w.mapMax; k++ {
		v := w.makeVal(k, w.oldPool)
		w.m[k] = v // 值按 typedmemmove 进桶 + 写屏障
		w.inserts++
		if w.inserts%1024 == 0 {
			got, ok := w.m[k]
			if !ok {
				failf("scenario=%s phase=grow worker=%d seed=%d key=%d: insert-readback missing", scenarioName, w.id, w.seed, k)
			}
			w.checkVal(got, k, w.oldPool.meta, "insert-readback", -1, "grow")
			atomic.AddInt64(&beats, 1)
		}
		if w.inserts%16384 == 0 {
			runtime.GC()
			atomic.AddInt64(&beats, 1)
		}
	}
	if got := int64(len(w.m)); got != w.mapMax {
		failf("scenario=%s phase=grow worker=%d seed=%d: len=%d want=%d", scenarioName, w.id, w.seed, got, w.mapMax)
	}
}

func (w *worker) deleteHalf(r int64) {
	for k := int64(0); k < w.mapMax; k += 2 {
		delete(w.m, k)
		w.deletes++
		if w.deletes%65536 == 0 {
			atomic.AddInt64(&beats, 1)
		}
	}
	if got := int64(len(w.m)); got != w.mapMax/2 {
		failf("scenario=%s phase=delete worker=%d round=%d seed=%d: len=%d want=%d", scenarioName, w.id, r, w.seed, got, w.mapMax/2)
	}
	w.youngValid = false
}

// reinsertYoung 用本轮新分配的 young 池重插被删除的一半键。返回后该池仅能经 map 存活。
//
//go:noinline
func (w *worker) reinsertYoung(r int64) poolDesc {
	yp := w.newYoungPool(r)
	for k := int64(0); k < w.mapMax; k += 2 {
		w.m[k] = w.makeVal(k, yp)
		w.inserts++
		if w.inserts%1024 == 0 {
			got, ok := w.m[k]
			if !ok {
				failf("scenario=%s phase=reinsert worker=%d round=%d seed=%d key=%d: readback missing", scenarioName, w.id, r, w.seed, k)
			}
			w.checkVal(got, k, yp.meta, "reinsert-readback", r, "reinsert")
			atomic.AddInt64(&beats, 1)
		}
	}
	if got := int64(len(w.m)); got != w.mapMax {
		failf("scenario=%s phase=reinsert worker=%d round=%d seed=%d: len=%d want=%d", scenarioName, w.id, r, w.seed, got, w.mapMax)
	}
	return yp.meta
}

// poolFor 返回键 k 当前值应使用的池：奇数键始终是增长期老值；偶数键在重插后是 young。
func (w *worker) poolFor(k int64) poolDesc {
	if k&1 == 0 && w.youngValid {
		return w.youngDesc
	}
	return w.oldPool.meta
}

// checkRange 遍历整张 map，每 every 项校验一个值的全部字段。
func (w *worker) checkRange(phase string, r int64, every int64) int64 {
	n := int64(0)
	for k, v := range w.m {
		n++
		if n%every == 0 {
			w.checkVal(v, k, w.poolFor(k), phase, r, "range")
		}
		if n&65535 == 0 {
			atomic.AddInt64(&beats, 1)
		}
	}
	return n
}

func (w *worker) traverseGrowth() {
	runtime.GC()
	if n := w.checkRange("grow-traverse1", -1, checkEvery); n != w.mapMax {
		failf("scenario=%s phase=grow-traverse worker=%d seed=%d: entries=%d want=%d", scenarioName, w.id, w.seed, n, w.mapMax)
	}
	runtime.GC()
	if n := w.checkRange("grow-traverse2", -1, checkEvery); n != w.mapMax {
		failf("scenario=%s phase=grow-traverse2 worker=%d seed=%d: entries=%d want=%d", scenarioName, w.id, w.seed, n, w.mapMax)
	}
}

func (w *worker) cycle(r int64) {
	w.deleteHalf(r)
	runtime.GC() // 删除墓碑后的清理 + map 桶晋升

	w.youngDesc = w.reinsertYoung(r)
	w.youngValid = true

	// reinsertYoung 已返回，young 节点/slice backing 只能经老 map 桶里的值存活。
	runtime.GC()
	if n := w.checkRange("post-gc", r, checkEvery); n != w.mapMax {
		failf("scenario=%s phase=post-gc worker=%d round=%d seed=%d: entries=%d want=%d", scenarioName, w.id, r, w.seed, n, w.mapMax)
	}
	runtime.GC()
	if n := w.checkRange("post-gc2", r, checkEvery); n != w.mapMax {
		failf("scenario=%s phase=post-gc2 worker=%d round=%d seed=%d: entries=%d want=%d", scenarioName, w.id, r, w.seed, n, w.mapMax)
	}
	w.rounds++
	atomic.AddInt64(&beats, 1)
}

func (w *worker) run(seconds int, deadline time.Time, fixed int64) {
	atomic.AddInt64(&started, 1)
	defer atomic.AddInt64(&finished, 1)

	w.build()
	runtime.GC()
	runtime.GC() // 老年代
	w.grow()
	w.traverseGrowth()

	r := int64(0)
	for {
		if seconds > 0 {
			if time.Now().After(deadline) {
				break
			}
		} else if r >= fixed {
			break
		}
		w.cycle(r)
		r++
		w.next = r
	}

	runtime.GC()
	if n := w.checkRange("final", w.next-1, checkEvery); n != w.mapMax {
		failf("scenario=%s phase=final worker=%d seed=%d: entries=%d want=%d", scenarioName, w.id, w.seed, n, w.mapMax)
	}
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
				failf("scenario=%s phase=watchdog seed=%d: 无 worker 进展 %s (beats=%d)", scenarioName, gSeed, time.Since(lastChange), cur)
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
	workers := envInt("STRESS_WORKERS", 2, 1, 16)
	hb := envInt("STRESS_HEARTBEAT", 5, 1, 60)
	seed := envSeed(1)
	fixed := int64(envInt("STRESS_FIXED_ROUNDS", 8, 1, 1000000))
	mapMax := int64(envInt("STRESS_MAP_MAX", 1<<18, 1024, 1<<20))
	gSeed = seed

	if sz := reflect.TypeOf(BigVal{}).Size(); sz <= 128 {
		failf("scenario=%s phase=preflight: BigVal size=%d want >128", scenarioName, sz)
	}

	fmt.Printf("scenario=%s phase=preflight go=%s goos=%s goarch=%s gomaxprocs=%d seed=%d seconds=%d workers=%d fixed_rounds=%d heartbeat=%ds map_max=%d value_size=%d\n",
		scenarioName, runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), seed, seconds, workers, fixed, hb,
		mapMax, reflect.TypeOf(BigVal{}).Size())

	baseGoroutines := runtime.NumGoroutine()
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	ws := make([]*worker, workers)
	for i := 0; i < workers; i++ {
		w := &worker{
			id:      int64(i),
			seed:    seed*1_000_003 + uint64(i+1)*7919,
			mapMax:  mapMax,
			oldBase: (int64(i) + 1) << 40,
		}
		w.youngBase = w.oldBase + (1 << 30)
		ws[i] = w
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
		failf("scenario=%s phase=final seed=%d: started=%d finished=%d workers=%d", scenarioName, seed, s, f, workers)
	}

	var roundsTotal, inserts, deletes, checks int64
	for _, w := range ws {
		roundsTotal += w.rounds
		inserts += w.inserts
		deletes += w.deletes
		checks += w.checks
		if seconds == 0 && w.next != fixed {
			failf("scenario=%s phase=final seed=%d worker=%d: rounds=%d want=%d", scenarioName, seed, w.id, w.next, fixed)
		}
		if w.inserts < w.mapMax {
			failf("scenario=%s phase=final seed=%d worker=%d: inserts=%d < map_max=%d", scenarioName, seed, w.id, w.inserts, w.mapMax)
		}
	}
	// 时间模式下 map 增长本身可能吃掉整个窗口（默认 1<<18 时）；增长阶段已做
	// 插入读回 + 两次 GC + 全量 range 校验，因此只要求固定模式必须完成轮次。
	if seconds == 0 && roundsTotal == 0 {
		failf("scenario=%s phase=final seed=%d: no rounds completed", scenarioName, seed)
	}

	ng := waitGoroutines(baseGoroutines, 5*time.Second)
	if ng > baseGoroutines+4 {
		failf("scenario=%s phase=final seed=%d: goroutines baseline=%d after=%d: goroutine leak", scenarioName, seed, baseGoroutines, ng)
	}

	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("metrics: rounds=%d inserts=%d deletes=%d map_checks=%d workers=%d map_max=%d gc_churn=%d heap_alloc=%d heap_objects=%d num_gc=%d goroutines=%d\n",
		roundsTotal, inserts, deletes, checks, workers, mapMax,
		atomic.LoadInt64(&gcCycles), m.HeapAlloc, m.HeapObjects, m.NumGC, ng)
	fmt.Printf("STRESS PASS %s\n", scenarioName)
}
