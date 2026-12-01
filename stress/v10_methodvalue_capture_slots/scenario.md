---
id: v10_methodvalue_capture_slots
priority: P0
covers: [L17, L06]
requires: []
default_seconds: 60
max_workers: 16
---

# 场景

方法值/闭包捕获槽（batch8 v10 条目）：方法值构造（code+receiver 两字段的闭包/方法值结构）与闭包捕获指针的栈槽，构造后立即 GC 再调用；捕获槽的"未初始化路径"：

- **值接收者方法值**：`mv := obj.sum`——code + **264B 接收者值拷贝**两字段结构（`bigRecv`：16 指针 + 16 字 + tail = 264B），构造后立即 GC 再调用；与直接调用 `obj.sum()` 对照（结果一致）；方法值复用跨多次 GC；
- **指针接收者方法值**：`pmv := pobj.psum`（code + 指针接收者）；
- **闭包捕获**：`f := func() *node { return p }`（p 局部）构造后 GC 再调用；捕获引用语义（p 重赋值后闭包跟随）；多捕获（p、s、`arr []*node`、big 264B——捕获变量本体与捕获槽双校验）；
- **捕获槽"未初始化路径"**：闭包 `fc`/方法值 `fm` 在 if 分支内创建，另一分支 GC，join 后按分支调用/跳过（未写槽必须为零可扫；base 奇偶随轮次交替走两个分支）；
- **方法表达式**：`bigRecv.sum(obj)`（接收者+参数构造后 GC）与 `bigRecv.sumExtra(obj, x, gcAndReturnNode(...))`（最后一个参数求值内 GC——参数区半写窗口）。

## 机制

- 脏栈铺垫：`dirtyRec`（深度 `d = 3 + r%48` 递归刷满指向短命堆对象的指针，depth 0 处 gcHelper 清扫成悬挂）+ `victimRec` 同签名同 carrier 同深度下降（帧尺寸一致）——`victimBody` 的捕获槽落在旧 dirtyRec 帧的脏字上（issue2 §2.1 手法，同 y01/g01）；
- 栈图把未写/垃圾捕获槽标活 → GC 扫到脏字（悬挂指针）→ 崩溃；已写捕获槽不标活 → 捕获对象被提前回收 → canary 失配（方法值调用结果与直接调用不一致 / checkNode 失配）。

## 不变量

1. 方法值调用结果与直接调用一致（`mv()` == `obj.sum()`，`pmv()` == `pobj.psum()`，`mx(obj)` == `bigRecv.sum(obj)`），且 == `bigRecvWant(seed,base)` 确定性期望；
2. 264B 接收者本体与拷贝全部 17 个指针字段 canary 正确（跨 GC 校验）；
3. 闭包捕获内容 canary：单捕获 `f()` 返回 `(seed, base+2000)` 节点、重赋值后返回 `base+2001`；多捕获 `g()` == 确定性期望；捕获变量本体（p/arr/big）跨 GC 完整；
4. 未初始化路径：branch A 调用 `fc()/fm()` 正确；branch B `fc == nil && fm == nil`（两分支随轮次交替覆盖）；
5. 形态计数 == 总轮数；`canary_checks > 0`；
6. 深度抖动覆盖 `[3,50]`，metrics 报 `depth_min/depth_max/depth_avg`；
7. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished == workers`；
8. 心跳持续增长，watchdog 6 个周期无进展 → FAIL（附全栈）；
9. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
10. 最后一行 `STRESS PASS v10_methodvalue_capture_slots`——官方 Go 恒 PASS；**崩溃 = 编译器 bug**（捕获槽未零化/栈图漏标），PASS = 本轮未触发。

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

- 进程崩溃（`found bad pointer in Go heap` / `pointer to free object` / `marked free object`）：**捕获槽未零化/栈图漏标**，某 gate GC 扫到脏槽——直接 FAIL（run.sh 按非零退出 + crash 文件判定）；
- `canary mismatch` / `nil *node` / `mv=... direct=... want=...` 失配：捕获对象被提前回收（已写捕获槽不标活）——**确定性 UAF**；
- `未初始化路径 fc/fm 非零`：未写捕获槽未保持零值；
- `no worker progress`：watchdog 超时（GC 卡死/窗口饿死），附全栈；
- `goroutines baseline ... leak`：收尾 goroutine 泄漏；
- `bigRecv size=... want=264`：场景自身结构退化（仅 preflight）；
- 只在 `window` 失败：漏标/并发窗口；`clobberfree` 失败：复用/释放后写。

## 运行

```bash
SUITE=stress FILTER=v10 STRESS_SECONDS=3 PROFILES=soak,window REPEAT=1 TIMEOUT=180 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
SUITE=stress FILTER=v10 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=10 PROFILES=base,clobberfree REPEAT=1 TIMEOUT=300 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
SUITE=stress FILTER=v10 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 BUILD_FLAGS=-race PROFILES=base REPEAT=1 TIMEOUT=400 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
```

## 来源

- `docs/research/stress_batch8_design.md` v10 条目（方法值/闭包捕获槽）；
- `stress/g01_goret_dirty_slot`（dirtyRec/victimRec 同型下降、零值/canary 双判据）；
- `stress/y01_anon_ret_dirty_slot`（264B 混合布局 canary 校验手法）；
- `issue/issue2.md` §2.1（脏栈制造 + 深度抖动）、§4（缺陷闭环四条件：槽未初始化 × 栈图描述 × 晚写窗口 × 脏字内容）。
