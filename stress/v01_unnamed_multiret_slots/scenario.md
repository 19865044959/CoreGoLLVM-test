---
id: v01_unnamed_multiret_slots
priority: P0
covers: [L17, L18]
requires: []
default_seconds: 60
max_workers: 16
---

# 场景

未命名多返回结果槽 × 表达式求值途中 GC。goret 根因族（g01/y01/y02）都打"命名结果"或"单结果"槽；本场景打**未命名多返回**的槽布局——多个返回表达式逐个求值的途中发生 GC，结果槽在首个 safepoint 前未写入：

- **五个形态**：`(*node, int64, *node)`（GC 在中间表达式内，首/末返回值未落槽）、`(int64, Big, *node)` Big 264B（GC 在第一个表达式内，Big/*node 槽未写）、`(Big, Big2, error)`（GC 在 Big2 构造表达式内）、`(any, []*node, string)`（接口/切片/字符串三槽）、嵌套 `return combineE(explodeWithGC(...), mkNode(...))`（多层结果槽）；
- `explodeWithGC` 制造垃圾 + 3 次显式 GC 后返回确定性 int64——GC 恰好落在"多返回表达式逐个求值"的窗口内；部分形态先构造值再 GC 再返回（临时槽跨 GC 存活断言 + 结果槽未写窗口）；
- 调用方在拿到返回值后**立即 gcGate() 再校验**：两个指针 canary + 标量、Big 全字段、接口断言、切片内容、字符串内容；
- weak 强引用断言（结果仍被强引用时不得被回收）；
- 每轮 gcChurn 并行（GOMAXPROCS=1 时 Gosched+Sleep(1ms)）；window profile（STW+checkmark）必跑为放大器。

## 与 goret 根因的关系与差异

- 共同根因（issue2 族）：**栈映射把某槽标为活指针，但该槽在首个 safepoint 前未初始化**；goret 修复覆盖命名结果，未命名多返回 + 表达式求值内 GC 的触发形态未专测；
- 与 y01（匿名单返回）的差异：多返回的槽分配/零化/栈图通常按"结果块"整体处理，且 GC 窗口由**表达式求值顺序**制造（不是 gate 手动插入）；
- 判据相同：官方 Go 恒 PASS；崩溃 = 编译器 bug（结果槽未入口清零/栈图漏标）；FAIL canary/零值 = 确定性 UAF。

## 不变量

1. 各形态返回值 canary 与 `(seed,base)` 公式一致：`*node.id/v`、Big/Big2 全字段、error code/seed、接口装箱指针、切片元素、字符串内容；
2. `explodeWithGC` 返回的标量 == `explodeVal(seed)`；E 形态嵌套后 == `explodeVal(seed)+base`（经 combineE 汇合）；
3. weak 强引用断言：结果仍被强引用时 `weak.Value() != nil` 且 canary 完整（每轮 1 次，共 rounds）；
4. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished == workers`；
5. 心跳持续增长，watchdog 6 个周期无进展 → FAIL（附全栈）；
6. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
7. 最后一行 `STRESS PASS v01_unnamed_multiret_slots`——官方 Go 恒 PASS；**崩溃 = 编译器 bug**，PASS = 本轮未触发。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤16） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | 确定性 ID/种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 60 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径（fatal error 现场） |

`.skip-envs` 含 `detector`：`efence=1` 破坏同 size class span 复用语义且大量小对象必然内存爆炸，本场景判据不依赖 efence。

## 失败判读

- 进程崩溃（`found bad pointer in Go heap` / `pointer ... to unallocated span` / `found pointer to free object` / `marked free object`）：**未命名多返回结果槽未入口清零/栈图漏标**，表达式求值内 GC 扫到脏槽——直接 FAIL；
- `canary mismatch` / `nil *node`：对象被提前回收或复用——**确定性 UAF**；
- `n=... want=...`：求值/汇合路径损坏；`接口断言失败` / `sl len=` / `s=... want=...`：接口/切片/字符串槽内容损坏；
- `结果仍被强引用却已回收`（weak）：结果槽漏标——最直接判据；
- `no worker progress`：watchdog 超时，附全栈；`goroutines baseline ... leak`：收尾 goroutine 泄漏；
- 只在 `window` 失败：漏标/并发窗口；`detector` 崩溃：释放对象被再次访问（UAF）。

## 运行

```bash
SUITE=stress FILTER=v01 STRESS_SECONDS=60 PROFILES=soak,window ./run.sh
SUITE=stress FILTER=v01 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=200 PROFILES=window ./run.sh
SUITE=stress FILTER=v01 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=20 PROFILES=base,clobberfree ./run.sh
BUILD_FLAGS=-race SUITE=stress FILTER=v01 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=5 PROFILES=base ./run.sh
```

## 来源

- `docs/research/stress_batch8_design.md` v01 条目（未命名多返回槽）；
- `stress/y02_multiret_slots`（多结果并置槽布局）、`stress/y01_anon_ret_dirty_slot`（匿名按值返回槽 + canary 方法论）；
- `issue/issue2.md` §4（槽未初始化 × 栈图描述 × 窗口扫描 × 脏字内容）；DIMENSIONS.md L17（栈映射）/L18（GC 生命周期与写屏障）。
