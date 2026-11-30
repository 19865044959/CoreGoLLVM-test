---
id: w07_goroutine_army_scan
priority: P0
covers: [L04, L17, L18]
requires: []
default_seconds: 60
max_workers: 8
---

# 场景

海量 goroutine 同时存活的栈扫描：每轮创建 **N 个** goroutine（`STRESS_GOROUTINES`，默认 20000；自测用 2000/500），每个持有一份指针密集帧后阻塞，全部就绪后主 goroutine 连续 `runtime.GC()`、后台 `gcChurn` 同时 GC，再分段唤醒并逐 goroutine 校验栈上指针槽。

每个 army goroutine 的帧（约 2KB 栈内 64 个指针槽）：

- `locals [32]*node`：32 个局部指针槽；
- `meta struct{ p [8]*node }`：1 个含 8 指针的结构；
- `arr [8]*node`：局部指针数组；
- `nodes [16]*node`：16 个堆 `node`（`newNode` noinline 分配，只被本 goroutine 栈引用），组成 `next` 环。

初始化后先向共享 `ready` channel 发一次计数信号，再按 `i%8` 落入不同阻塞形态（保持栈活着）：

| mode | 占比 | 阻塞形态 |
|---|---|---|
| 0 | 4/8 | 各自的 unbuffered `chan struct{}`（`<-u.ch`） |
| 1 | 1/8 | `select` 在两个 channel 上等待 |
| 2 | 1/8 | `sync.Mutex`：主 goroutine spawn 前持锁，goroutine 阻塞在 `Lock` |
| 3 | 1/8 | `sync.WaitGroup`：每 goroutine 一个、计数 1，阻塞在 `Wait` |
| 4 | 1/8 | 短 `time.Sleep`（20ms）循环 + release channel（timer-wait 栈状态） |

主流程每轮：

1. spawn 全部 N 个 goroutine（mode 2/3 在 spawn 前由主 goroutine 预先 `Lock`/`Add(1)`）；
2. 收满 N 个 `ready` 并 `spawn.Wait()`（`sync.WaitGroup` + ready channel 计数双重确认全部就绪），记录 `goroutines_peak`；
3. 连续 `runtime.GC()` 默认 4 次（`STRESS_GC_PASSES`），每次扫描全部 N 份阻塞栈；期间后台 `gcChurn` 也在 GC；
4. **分段释放**：先释放前一半，chunk 化（N/32，最小 32）地唤醒并逐个从每 goroutine 的 `ver` channel 收取校验结果，chunk 间 `Gosched` + 1ms 休眠避免 2 万个 goroutine 同时唤醒的调度尖峰；
5. 显式 `runtime.GC()`，再释放后一半并同样校验；
6. 唤醒后的 goroutine 逐槽校验 `locals/meta.p/arr/nodes` 的 canary 与 `next` 环（64 槽/goroutine），然后退出；本轮收尾回到 goroutine 基线再进下一轮。

独立 `gcChurn` 持续分配 + `runtime.GC()`（GOMAXPROCS=1 时 `Gosched` + `Sleep(1ms)`）；`STRESS_WORKERS` 个 army worker 并行，总 goroutine 数按 `STRESS_GOROUTINES` 均分（默认 1 个 worker 管完整 army）。

## 规模参数

- `STRESS_GOROUTINES`：每轮同时存活的 goroutine 总数，默认 **20000**（自测 2000；`-race` 自测 500），上下限 16–200000。20k × ~2KB 栈 ≈ 40MB，与 soak 的 `GOMEMLIMIT=256MiB` 兼容；
- `STRESS_WORKERS`：把总数均分给多个 army worker（默认 1，≤8），每个 worker 独立 ready/release/段释放流程；
- `STRESS_GC_PASSES`：就绪后的连续全量 GC 次数（默认 4）；
- scratch 内存：每 goroutine 2 个 channel + 1 个 buffered `ver` channel + 16 个 heap node；20k 规模实测 heap ~10MB、RSS ~120MB。

## 机制空白

- u07 是短 goroutine churn（同时存活少），s04 是抢占风暴但并存规模小；本场景是 **2 万+ 同时存活** 的 markroot/栈扫描规模压力；
- 同一批 GC 扫描中混合 channel/select/mutex/WaitGroup/timer-wait 五种阻塞栈状态；
- 分段唤醒/校验期间 GC 持续进行——唤醒是并发标记外的栈状态转换窗口；
- 栈上指针槽的 liveness：64 个槽在阻塞点必须都被视为活根，漏扫即对象回收 → canary 失配。

## 不变量

1. `ready` 计数恰好为 `STRESS_GOROUTINES`，且 `spawn` WaitGroup 归零（全部 goroutine 完成初始化并到达阻塞前哨）；
2. 每个 goroutine 唤醒后 64 个指针槽全部非 nil、`v/id` 与确定性 magic 一致，`next` 环指向本帧的对应 node；
3. 两段释放之间显式 GC，第一段全部校验完成后再释放第二段（`releaseRange` 按 chunk 串行收结果）；
4. 每轮检查次数 = N × 64；固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished`；
5. 每轮唤醒收尾后 goroutine 回落到本轮基线（+4 容差）；最终回全局基线（+4）；
6. 最后一行 `STRESS PASS w07_goroutine_army_scan`。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_GOROUTINES` | 20000 | 每轮同时存活的 goroutine 总数（16–200000） |
| `STRESS_WORKERS` | 1 | army worker 数（≤8，总数均分） |
| `STRESS_GC_PASSES` | 4 | 就绪后的连续 `runtime.GC()` 次数 |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | 种子（失败输出带出） |
| `STRESS_FIXED_ROUNDS` | 8 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

## 失败判读

- `phase=verify unit=... mode=...: locals[..]/meta.p[..]/arr[..]/nodes[..] corrupted`：该 goroutine 帧内指针槽内容损坏——阻塞栈漏扫/栈复制错位/UAF（`clobberfree`/`soak` 下最敏感）；
- `checks=... want=64`：goroutine 未完成全槽校验（提前失败/控制流异常）；
- `unknown blocking mode`：场景自身 mode 映射损坏（仅逻辑错误）；
- `phase=round ... goroutines baseline=...`：某轮 goroutine 未退出，泄漏或唤醒丢失；
- `phase=watchdog`：ready/GC/释放阶段卡死（例如 channel 唤醒丢失），附全栈；
- `phase=final ... goroutine leak`：最终基线未回落；
- 只在 window（GOMAXPROCS=1、GOGC=off、gcstoptheworld=2）下失败：与单 P 的唤醒/STW 扫描窗口相关。

## 运行

```bash
SUITE=stress FILTER=w07 STRESS_GOROUTINES=2000 STRESS_SECONDS=3 PROFILES=soak,window REPEAT=1 TIMEOUT=180 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
SUITE=stress FILTER=w07 STRESS_GOROUTINES=2000 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=10 PROFILES=base,clobberfree REPEAT=1 TIMEOUT=240 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
SUITE=stress FILTER=w07 STRESS_GOROUTINES=500 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 BUILD_FLAGS=-race PROFILES=base REPEAT=1 TIMEOUT=400 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
# 默认 2 万规模
SUITE=stress FILTER=w07 STRESS_SECONDS=60 PROFILES=soak ./run.sh
```

## 来源

- `go/src/runtime/mgcmark.go`（markroot / 栈扫描）、`go/src/runtime/stack.go`（stack map / liveness）
- 第六批设计 `docs/research/stress_batch6_design.md` w07；既有 `stress/u07_goroutine_spawn_churn`（短 churn）、`stress/s04_preempt_storm_soak`（抢占）
