---
id: v09_loop_reinit_locals
priority: P0
covers: [L17, L11]
requires: []
default_seconds: 60
max_workers: 16
---

# 场景

循环重初始化局部（batch8 v09 条目）：循环体每轮重新声明的局部（`[16]*node` 数组、`interface`、`slice`、`string`、264B `Big` struct），循环体**顶部先 GC** 再赋值；每轮校验上一轮未用到的槽必须为零、本轮赋值 canary 正确：

- **部分赋值互补模式**：数组元素 `(j+i)%3 != 0` 才赋值——未赋值集合与上一轮互补（上轮已赋值槽本轮未赋值），复用后未零化必然残留旧值 → nil 校验失配（确定性检测）；
- **条件跳过赋值**：`iface` 每 4 轮跳过、`Big` 每 5 轮跳过——跳过轮该局部保持零（声明即零化必须每轮生效）；
- **携带槽跨迭代活越**：`carried` 数组/接口声明在循环外、每轮赋值、循环外使用最后一轮的值——零化点不得早于循环（误零化会在循环外读到零值）；携带槽在窗口 GC 时仍持上轮已死指针，误标活 → 扫到悬挂 → 崩溃；
- **双循环嵌套**：内层声明局部，外层 GC 在内层循环外——zero-point 支配层级（外层局部跨内层循环活越必须标活；内层局部在外层 GC 处已死不得标活）；
- 每轮 GC churn（背景 gcChurn + 循环内 gcHelper），window 必跑。

## 机制

- 零值校验：未赋值路径上局部必须 == Go 零值（接口 nil、slice nil、string ""、指针 nil、数组元素 nil）；canary：已赋值路径值完整（`nodeMagic(seed,id)`）；
- 崩溃即命中：误把"仍持上轮已死指针"的携带槽/旧槽标活 → GC 扫到悬挂指针（bad pointer / pointer to free object）；
- 本场景的脏条件天然由循环复用产生（上轮值在顶部 GC 时已是死值，下一窗口 GC 若误标活即扫悬挂），无需 dirtyRec 铺垫。

## 不变量

1. 每轮未赋值数组元素 == nil、跳过轮 iface == nil、跳过轮 Big 全指针 nil；
2. 每轮已赋值数组元素/slice 三元素/iface 内容 canary 与 `(seed,id)` 确定性公式一致（窗口 2 GC 后校验）；
3. 循环外 `carried[1]`/`carriedIface` == 最后一轮的值（跨迭代活越，零化点不得早于循环）；
4. 嵌套：内层槽零值/canary 同 1/2；外层槽跨内层全部 GC 活越（内层底部 GC 与外层 GC 两处校验）；
5. 形态计数 == 2 × 总轮数（loopBody + nestedBody）；`canary_checks > 0`；
6. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished == workers`；
7. 心跳持续增长，watchdog 6 个周期无进展 → FAIL（附全栈）；
8. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
9. 最后一行 `STRESS PASS v09_loop_reinit_locals`——官方 Go 恒 PASS；**崩溃 = 编译器 bug**（循环 zero-point 错位/栈图漏标），PASS = 本轮未触发。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤16） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | 确定性 ID/种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 100 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径（fatal error 现场） |

## 失败判读

- 进程崩溃（`found bad pointer in Go heap` / `pointer to free object` / `marked free object`）：**循环 zero-point 错位/栈图漏标**，某 gate GC 扫到悬挂槽——直接 FAIL（run.sh 按非零退出 + crash 文件判定）；
- `未赋值槽非零` / `跳过轮未保持零`：复用后未零化（zero-point 被跳过/错位）——**确定性错误**；
- `canary mismatch` / `nil *node`：对象被提前回收（已写槽不标活）——**确定性 UAF**；
- `零化点早于循环`（carried 失配）：携带槽被误零化——循环 zero-point 支配关系错误；
- `no worker progress`：watchdog 超时（GC 卡死/窗口饿死），附全栈；
- `goroutines baseline ... leak`：收尾 goroutine 泄漏；
- `Big size=... want=264`：场景自身结构退化（仅 preflight）；
- 只在 `window` 失败：漏标/并发窗口；`clobberfree` 失败：复用/释放后写。

## 运行

```bash
SUITE=stress FILTER=v09 STRESS_SECONDS=3 PROFILES=soak,window REPEAT=1 TIMEOUT=180 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
SUITE=stress FILTER=v09 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=10 PROFILES=base,clobberfree REPEAT=1 TIMEOUT=300 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
SUITE=stress FILTER=v09 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 BUILD_FLAGS=-race PROFILES=base REPEAT=1 TIMEOUT=400 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
```

## 来源

- `docs/research/stress_batch8_design.md` v09 条目（循环重初始化局部）；
- `stress/y01_anon_ret_dirty_slot`（Big 264B 混合布局、checkBig 哨兵校验、carrier 刷脏手法）；
- `stress/g01_goret_dirty_slot`（零值/canary 双判据）；
- `issue/issue2.md` §2（未初始化槽 + GC 窗口）、§4（缺陷闭环四条件）。
