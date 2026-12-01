---
id: v06_condinit_ptr_arrays
priority: P0
covers: [L17, L11]
requires: []
default_seconds: 60
max_workers: 32
---

# 场景

与 v05 同族（栈映射把槽标为活指针、槽在首个 safepoint 前未初始化），但局部是**大指针数组**：`[64]*node`、`[8][8]*node`、`[16]kv{p *node}`、`[32]string` 四个 shape（各一 noinline 函数，每轮全跑）+ defer 变体。条件分支只初始化一部分下标（predicate `(i*31+mix)%4==0` 等，mix 由 seed/轮次/迭代派生、非常量），GC 在部分初始化后；校验已写下标 canary、未写下标 == nil（或零值）。

关键形态：

- **循环内反复声明**（3 次迭代，每轮迭代重新零化）：`for it { var a [64]*node; ... }`，零化点必须在循环头/进入时；`runtime.GC()` 在每轮迭代**顶部**（刚零化、未写任何下标，顶部后全数组显式校验 nil/零值）与**部分初始化后**（按 predicate 校验）；
- **栈数组取址经 noinline 函数使用**：`useArrXX(&a, ...)` 内部 `runtime.GC()` 后复验——确保数组是栈对象且不逃逸（`-m` 已验证：四个 shape 数组与 arr64Defer 的 defer 闭包均 `func literal does not escape`/无 `moved to heap`，即 open-coded defer 下**栈对象被 defer 捕获**，未被堆化）；
- **defer 变体（arr64Defer）**：defer 闭包捕获栈数组，defer 执行体 `runtime.GC()` 后按 predicate 校验；函数返回前再 GC + 校验，每轮 defer 恰好执行一次（断言 `deferChecks==rounds`）。

每轮先 `dirtyArr`（noinline）用新鲜短命对象刷满同形栈帧并帧内 GC 清扫成悬挂指针，shape 帧复用这些字时：未重新清零即被顶部 GC 命中（崩溃）或被零值校验命中。分支 `branch=(r+seed)&1` 轮换，固定轮数 ≥2 时断言两种分支全覆盖。

## zero-point 机制

- 被探缺陷：数组零初始化点未在循环头/进入时生效（漏零化、零化被提升出循环未重做），或部分初始化后的 GC 栈图把未写元素标为活指针——扫到陈旧栈垃圾即崩溃，读取出非零即断言命中；
- 顶部 GC 后显式读全数组（读前无任何写），保证 GC 的 safepoint 处数组是"活但未初始化"；未写元素在每次 GC 后都被断言为零值/nil；
- 取址 + noinline 使用强制数组留在栈上（地址逃逸则语义退化为堆对象——已用 `-m` 确认未发生）。

## 不变量

1. 每轮 4 shape 全跑 + defer 变体；`branch` 轮换，固定轮数 ≥2 时 `branchSeen==0x3`；
2. 循环顶 GC 后：整个数组全 nil/零值（零化点在循环头生效）；
3. 部分初始化后与 useArrXX 内 GC 后：predicate 下标 canary 精确、非 predicate 下标严格 nil/零值；
4. defer 变体：defer 执行体 GC 后校验通过，且每 worker `deferChecks==rounds`（每轮恰好一次）；
5. shape 帧内 GC 后 young 池节点完好（根 = shape 帧元素/本帧 slice）；
6. 固定模式每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮，`started==finished`；收尾 goroutine 回基线（+4 容差）；
7. 末行 `STRESS PASS v06_condinit_ptr_arrays`。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤32） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | 分支/predicate/ID 种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 32 | `seconds=0` 时每 worker 轮数（≥2 时断言分支全覆盖） |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

## 失败判读

- `循环顶 GC 后 a[...]=... 非 nil/非零 (零化点未在循环头生效)`：每轮迭代重新零化未生效（漏零化/提升出循环）；
- `未写下标 ... 非 nil (zero-point)`：部分初始化后 GC 前未写元素被污染；
- `canary id=... want=... (漏扫描/UAF)`：已写元素在 GC 后损坏或对象被回收；
- 进程崩溃（`found bad pointer` / `invalid pointer found on stack` / `pointer to free object`）：GC 扫到未初始化元素的陈旧垃圾——命中即失败；
- `deferChecks != rounds`：defer 变体未逐轮执行（场景退化）；
- `无 worker 进展`：watchdog 超时，附全栈；
- `goroutines baseline ... leak`：收尾 goroutine 泄漏；
- `-race` 下失败：数据竞争（设计无共享可写状态，正常应无报告）。

## 运行

```bash
SUITE=stress FILTER=v06 STRESS_SECONDS=60 PROFILES=soak,soak-single ./run.sh
SUITE=stress FILTER=v06 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=32 PROFILES=base,clobberfree ./run.sh
BUILD_FLAGS=-race SUITE=stress FILTER=v06 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 PROFILES=base ./run.sh
```
