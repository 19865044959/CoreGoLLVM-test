---
id: v07_switch_partial_init
priority: P0
covers: [L17, L11]
requires: []
default_seconds: 60
max_workers: 32
---

# 场景

与 v05/v06 同族（栈映射把槽标为活指针、槽在首个 safepoint 前未初始化），触发形态换成 **switch 分支部分初始化**：每个 case 初始化**不同局部**，未执行 case 的局部在 join 处必须保持零值。单个 noinline 函数（`switchPartial`）内两个 switch 每轮都跑，局部混合：`p0/p1 *node`、`s0/s1 string`、`i0/i1 any`、`sl0 []*node`、`a0 [8]*node`：

- **8-case 平铺 switch**（`entry8=(r+seed)%8`）：仅 entry 一个 case 执行；每个 case **入口 gcHelper()**（进入"本 case 局部尚未初始化"的路径），case 内初始化该局部（young 池 canary / 带 r 的 string / 双节点 slice / a0[0]）；
- **32-case fallthrough 链**（`entryF=(r+seed)%32`）：窗口 `[entryF,31]` 连续执行（覆盖"多个 case 连续初始化不同字段子集"的全部窗口大小 1..32），每个 case 入口 gcHelper()，case j 初始化 `local(j%8)` 的 **variant j**（指针/interface 用新鲜 canary 节点、string 带 j、slice 两个节点、`a0[j/8]`），后续同局部 case 覆盖前值。

两个 switch **共享同一帧局部**，join 处 `runtime.GC()` 后按"最后写者"校验（fallthrough 窗口内 variant j > 平铺 entry8 variant > 零值）：已写局部 canary 精确、未写局部严格零值。每轮先 `dirtySwitch`（noinline）用新鲜短命对象刷满同形栈帧并帧内 GC 清扫成悬挂指针，switchPartial 帧复用这些字时：未重新清零即被 case 入口 GC 命中（崩溃）或被零值校验命中。

## zero-point 机制

- 被探缺陷：多分支 CFG 中 alloca 零初始化点未支配未执行 case 的路径——case 入口的 gcHelper safepoint 处，本 case 及其他未初始化局部被栈扫描：正确实现看到零值；缺陷实现扫到陈旧栈垃圾（崩溃）或 join 校验读出非零；
- 每个 case 入口的 gcHelper 保证"进入未初始化 case 的路径"必有一个 GC；两处 join GC 覆盖平铺/fallthrough 各自的写入后窗口；
- 覆盖断言：固定轮数 ≥8 时 `entry8Seen==0xFF`（8 个平铺 case 全覆盖）；≥32 时 `entryFSeen==0xFFFFFFFF`（32 个 fallthrough 入口全覆盖）。

## 不变量

1. 每轮 `entry8=(r+seed)%8`、`entryF=(r+seed)%32`；固定轮数 ≥8/≥32 时对应入口全覆盖；
2. 平铺 join GC 后：`entry8` case 的局部 canary 正确，其余 7 个局部 + 未写 a0 元素严格零值；
3. fallthrough join GC 后：窗口内各局部 == 最后写者 variant（j 最大者），窗口外且平铺未写的局部严格零值；a0 仅 cases 5/13/21/29 写 a0[0..3]，a0[4..7] 恒 nil；
4. switch 帧内 GC 后 young 池节点完好（根 = switch 帧局部/本帧 slice）；
5. 固定模式每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮，`started==finished`；收尾 goroutine 回基线（+4 容差）；
6. 末行 `STRESS PASS v07_switch_partial_init`。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤32） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | 入口/ID 种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 64 | `seconds=0` 时每 worker 轮数（≥8 断言平铺全覆盖；≥32 断言 fallthrough 全覆盖） |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

## 失败判读

- `未写入却非 nil/非零 (zero-point)`：未执行 case 的局部未保持零值（多分支 zero-point 缺陷）；
- `canary id=... want=... / s0=... want=... (漏扫描/覆盖)`：已写局部在 GC 后损坏或后续 case 覆盖未生效；
- 进程崩溃（`found bad pointer` / `invalid pointer found on stack` / `pointer to free object`）：case 入口 GC 扫到未初始化局部的陈旧垃圾——命中即失败；
- `entry8/entryF coverage=...`：固定轮数下入口未全覆盖（场景退化）；
- `无 worker 进展`：watchdog 超时，附全栈；
- `goroutines baseline ... leak`：收尾 goroutine 泄漏；
- `-race` 下失败：数据竞争（设计无共享可写状态，正常应无报告）。

## 运行

```bash
SUITE=stress FILTER=v07 STRESS_SECONDS=60 PROFILES=soak,soak-single ./run.sh
SUITE=stress FILTER=v07 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=64 PROFILES=base,clobberfree ./run.sh
BUILD_FLAGS=-race SUITE=stress FILTER=v07 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 PROFILES=base ./run.sh
```
