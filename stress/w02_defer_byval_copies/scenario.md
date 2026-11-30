---
id: w02_defer_byval_copies
priority: P0
covers: [L17, L04]
requires: []
default_seconds: 60
max_workers: 32
---

# 场景

`defer` 的**按值大拷贝**。`Big` = 264B（16 个指针 + words/pad），`//go:noinline func consumeBigCopy(bv Big, tag int64) int64` 每次执行**先 `runtime.GC()`**，随后逐字段校验：`Seq == tag`、每个指针指向 `tag*100+i` 的新分配短命 node（`v == nodeMagic(id)`）、`Words/Pad` 与 tag 的确定性公式一致。这些 node **只被 defer 记录中的指针引用**，若记录未被正确扫描/复制，GC 后即 canary 失配。

递归函数 `rec(d int, bv Big)` 每层：

1. `bv` 由上层按值传入（该层快照：指针 + words + pad），本身已在参数区产生一次拷贝；
2. `defer consumeBigCopy(bv, int64(d))`——**defer 语句处再按值拷贝进栈上 defer 记录**；
3. 改写局部 `bv`（defer 必须保留 defer 时刻快照，改写用于检测“延迟到返回时才拷贝”）；
4. 递归 `rec(d-1, makeLayer(d-1))`；返回时按 LIFO 执行全部 defer，每次 inner GC。

`depth` 由 seed 派生，范围 **200–600**：数百个 defer 记录 × 264B，栈占用数百 KB，递归中触发多次栈增长，defer 记录随栈复制。depth 上限 600 与 Big 264B 的乘积约 158KB，远低于普通 goroutine 栈上限（保守取 600）。

变体：

- `recNest`：某一层的 defer 是闭包，闭包内**再 defer** `consumeBigCopy`（defer 里再 defer），该层的 consume 由内层 defer 承担；
- `recPanic` + `recoverPanic`：递归到最底层 panic（payload 含指针），展开路径执行同批 defer（记录在展开中复制/移动），每层 defer 内 GC；recover 后校验 payload 指针；
- defer 内 `runtime.GC()`：由 `consumeBigCopy` 的每次执行覆盖。

校验：每个 defer 执行时 `bv` 内容 == 该层期望（由 tag 唯一决定）；全部 defer 执行总次数 == 所有调用 depth 之和；`rec`/`recNest` 返回值 sum == 闭式公式 `Σ layerSum(d)`。独立 GC churn goroutine 并发施压；window（GOMAXPROCS=1 + STW）必跑。

来源：`go/src/runtime/panic.go`（deferproc/deferreturn、open-coded defer 记录与 panic 展开）、`go/src/cmd/compile/internal/ssagen/ssa.go`（defer 参数按值拷贝、open-coded defer 的栈上记录）、z05（只打指针参数 defer，未覆盖 byval 大拷贝）。

## 机制空白

z05 的 defer 只带指针参数，**没有 byval 大拷贝进 defer 记录**；w02 专打“大结构 + 指针副本进 defer 记录 → 递归中栈增长/复制 → 每次 defer 执行时 GC”的组合，以及 panic 展开路径上的记录复制。

## 不变量

1. 每次 defer 执行时 `bv.Seq == tag`，16 个指针字段指向正确 node（id/v/tag），`Words/Pad` 与公式一致——任何失配立即 FAIL；
2. 局部 `bv` 在 defer 语句后被改写，defer 仍必须看到 defer 时刻的快照（copy-time 语义）；
3. `rec` 与 `recNest` 的返回值 sum == `Σ layerSum(d)` 闭式公式；
4. 全部 defer 执行次数 == 各调用 depth 之和（聚合精确计数）；嵌套 defer 闭包执行次数 == 嵌套调用轮数；panic recover 次数 == panic 轮数；
5. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished`；
6. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
7. 最后一行 `STRESS PASS w02_defer_byval_copies`。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤32） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒，defer 执行也计数），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | 深度派生种子（depth=200..600），失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 32 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

## 失败判读

- `defer did not capture the value at defer time`：defer 记录不是 defer 语句处的快照（by-ref/延迟拷贝）——copy-time 语义错误；
- `ptr[...] ... canary ... corrupted or target reclaimed/UAF`：defer 记录中的指针在 GC 后指向已回收/复用 node（记录栈图漏标、栈复制丢指针、记录提前释放）；
- `words[...]` / `pad[...]` mismatch：按值拷贝不完整（截断/偏移错误）；
- `sum=... want=...`：递归返回值或闭式公式不符（帧损坏）；
- `defer executions=... want=...`：有 defer 未执行（展开/记录生命周期错误）；
- `payload ptr[...] corrupted`：panic payload 在展开中被回收/破坏；
- `no worker progress`：watchdog 超时（深递归/GC 卡死），附全栈；
- `goroutines baseline ... leak`：收尾 goroutine 泄漏；
- 仅在 `soak`/`clobberfree` 下失败：defer 记录指针 liveness/栈复制问题；base 也失败多为拷贝逻辑错误。

## 运行

```bash
SUITE=stress FILTER=w02 STRESS_SECONDS=3 PROFILES=soak,window REPEAT=1 ./run.sh
SUITE=stress FILTER=w02 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=10 PROFILES=base,clobberfree REPEAT=1 ./run.sh
SUITE=stress FILTER=w02 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 BUILD_FLAGS=-race PROFILES=base REPEAT=1 ./run.sh
```
