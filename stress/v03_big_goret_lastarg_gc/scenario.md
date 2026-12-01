---
id: v03_big_goret_lastarg_gc
priority: P0
covers: [L17]
requires: []
default_seconds: 60
max_workers: 16
---

# 场景

大结构 goret 槽——GC 在最后一个返回表达式内。issue_x05/g01 最小回归的强化：大匿名返回槽（Big 528B，指针位跨两个位图 word）与"最后一个返回表达式内含 GC"的组合（**返回槽扫描窗口**）：

- **三个形态**：`(Big, int64)` = `return makeBig(seed), explodeWithGC(seed)`（大结构 + GC 在最后一个表达式内——makeBig 临时槽跨 GC，int64 结果槽在 GC 期间未写）；`(Big, Big2)`、`(Big, *node)`（最后一个表达式先构造值再 GC 再返回——临时槽跨 GC + 其余结果槽未写）；
- **深度抖动**：dirtyRec 递归（`d=3+i%64`，同 y01 手法）在调用前后改变栈布局——dirtyRec 各层帧刷满短命指针后 depth 0 `gcGate()` 清扫成悬挂，victimRec 同深度下降（同签名同 carrier → 帧尺寸一致），使返回槽落在脏字上；
- 调用方在拿到返回值后立即 `gcGate()` 再分字段消费 Big 全字段 canary（叶子内 + caller 双重校验）；
- weak 强引用断言（每轮 1 次）；每轮 gcChurn 并行；window profile（STW+checkmark）必跑为放大器。

## 与 goret 根因的关系与差异

- 与 x05/g01（最小回归形态）的差异：x05 的 GC 插入点由 panic/Goexit 载体制造；本场景的 GC **直接位于最后一个返回表达式内部**——返回槽在 GC 期间必定未写，且 Big 临时槽同时受"跨 GC 存活"与"结果槽未写"双重考验；
- 与 y01 的差异：y01 是单返回 + gate 手动窗口；本场景是双返回 + 表达式求值内 GC + dirty/victim 深度抖动（d=3+i%64）；
- 判据相同：官方 Go 恒 PASS；崩溃 = 编译器 bug（返回槽未入口清零/栈图漏标）；FAIL canary/零值 = 确定性 UAF。

## 不变量

1. 各形态返回值 canary 与 `(seed,base)` 公式一致：Big/Big2 全字段（Ptrs/Tail/Words/Pad/Seq/N0/N1）、`*node.id/v`、`explodeWithGC` 标量 == `explodeVal(seed)`；
2. weak 强引用断言：结果仍被强引用时 `weak.Value() != nil` 且 canary 完整（每轮 1 次，共 rounds）；
3. 深度抖动覆盖 `[3,66]`（d=3+i%64）；每轮 3 个下降（3 形态）；
4. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished == workers`；
5. 心跳持续增长，watchdog 6 个周期无进展 → FAIL（附全栈）；
6. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
7. 最后一行 `STRESS PASS v03_big_goret_lastarg_gc`——官方 Go 恒 PASS；**崩溃 = 编译器 bug**，PASS = 本轮未触发。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤16） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | 确定性 ID/种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 40 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径（fatal error 现场） |

`.skip-envs` 含 `detector`：`efence=1` 破坏同 size class span 复用语义且大量小对象必然内存爆炸，本场景判据不依赖 efence。

## 失败判读

- 进程崩溃（`found bad pointer in Go heap` / `pointer ... to unallocated span` / `found pointer to free object` / `marked free object`）：**大返回槽未入口清零/栈图漏标**，最后一个表达式内的 GC 扫到脏槽——直接 FAIL；
- `canary mismatch` / `nil *node`：对象被提前回收或复用——**确定性 UAF**；
- `n=... want=...`：标量求值路径损坏；`Words/Pad/Seq` 失配：大槽内容损坏；
- `结果仍被强引用却已回收`（weak）：返回槽漏标——最直接判据；
- `no worker progress`：watchdog 超时，附全栈；`goroutines baseline ... leak`：收尾 goroutine 泄漏；
- 只在 `window` 失败：漏标/并发窗口；`detector` 崩溃：释放对象被再次访问（UAF）。

## 运行

```bash
SUITE=stress FILTER=v03 STRESS_SECONDS=60 PROFILES=soak,window ./run.sh
SUITE=stress FILTER=v03 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=200 PROFILES=window ./run.sh
SUITE=stress FILTER=v03 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=20 PROFILES=base,clobberfree ./run.sh
BUILD_FLAGS=-race SUITE=stress FILTER=v03 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=5 PROFILES=base ./run.sh
```

## 来源

- `docs/research/stress_batch8_design.md` v03 条目（大结构 goret 槽 + GC 在最后一个表达式内）；
- `stress/y01_anon_ret_dirty_slot`（dirtyRec/victimRec 深度抖动手法）、`stress/x05_goexit_panicframe`（匿名按值返回槽命中点）；
- `issue/issue_x05.md`（最小回归：匿名按值返回大结构体返回槽未零初始化）；DIMENSIONS.md L17（栈映射）。
