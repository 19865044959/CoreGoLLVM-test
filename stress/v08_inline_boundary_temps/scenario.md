---
id: v08_inline_boundary_temps
priority: P0
covers: [L17, L11]
requires: []
default_seconds: 60
max_workers: 16
---

# 场景

内联边界临时槽（batch8 v08 条目）：可内联小函数（指针参数 + 内部 GC 点）内联进调用方后，参数/结果映射到**调用方临时槽**；`gcHelper()`（noinline 承载 GC）落在"参数槽未完全写好 / 结果槽未写"的边界上：

- 可内联小函数：`tiny(a, b *node) int64`、`tinyIface(i any) int64`、`tinyAgg([4]*node) int64`、`tinyCtor(seed, id) *node`（内联分配结果）、`tinyGated`（函数体内置 GC 点）、`tinyChain`（链式 ctor + 中间 GC）；
- 调用方形态（构造参数临时槽与使用返回值之间插入 noinline gcHelper 的 GC）：
  - a) `x := tiny(tinyCtor(s), gcAndReturnNode(s))`——第二参数求值内 GC：参数0已写、参数1/结果槽未写（求值顺序边界）；
  - b) `r := tinyCtor(s); gcHelper(); use(r)`——内联分配结果跨 GC 活越（live-across-call spill 槽）+ 取址导出强制栈槽变体（`&r` 存入不逃逸 chan 经 GC 读回，y09 手法）；
  - c) `tiny(tinyCtor(a), tinyCtor(b))` 纯链式 + `tinyChain`（链式 ctor 之间插入中间 GC，整体可内联）；
  - d) `tinyAgg([4]*node{...})` 内联聚合参数——聚合字面量临时槽，元素构造**中途 GC**（元素用 `gcAndReturnNode` 函数调用填充）；
  - e/f/g) 内置 GC 点内联、接口临时槽（装箱后 GC 再读回）、同一调用点循环复用（每轮顶部 GC，同栈位反复）。
- 每个可内联函数配 `//go:noinline` 对照版本，同参数同校验，**结果必须一致**（内联路径 vs callee 参数区两条实现路径都覆盖）。

## 机制

- 脏栈铺垫：`dirtyRec`（深度 `d = 3 + r%48` 递归，各层帧刷满指向短命堆对象的指针，depth 0 处 gcHelper 清扫成悬挂）+ `victimRec` **同签名同 carrier 同深度下降**（帧尺寸一致）——`victimBody` 的局部槽落在旧 dirtyRec 帧的脏字上（issue2 §2.1 手法，同 y01/g01）；
- 若栈图把未写临时槽标活 → GC 扫到脏字（悬挂指针）→ 崩溃（found bad pointer / pointer to free object）；槽已写却不标活 → 对象被提前回收 → canary 失配；
- 内联由官方编译器保证（`go build -gcflags=-m` 可验 `can inline tiny/tinyCtor/tinyAgg/tinyIface/tinyGated/tinyChain`）；tinyChain 若不内联则覆盖自身帧参数/结果槽——两种结果都命中内联边界临时槽路径。

## 不变量

1. 每个形态的内联版本与 noinline 对照版本结果一致（`want` 由 `(seed,id)` 确定性公式给出）；
2. 所有指针参数/返回值 canary 正确（`checkNode`：id + `nodeMagic(seed,id)` 双重校验），跨 gcHelper 窗口读回；
3. `victimBody` 每轮完成一次（形态计数 == 总轮数）；`canary_checks > 0`；
4. 深度抖动覆盖 `[3,50]`，metrics 报 `depth_min/depth_max/depth_avg`；
5. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished == workers`；
6. 心跳持续增长，watchdog 6 个周期无进展 → FAIL（附全栈）；
7. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
8. 最后一行 `STRESS PASS v08_inline_boundary_temps`——官方 Go 恒 PASS；**崩溃 = 编译器 bug**（内联后临时槽未零化/栈图漏标），PASS = 本轮未触发。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤16） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | 确定性 ID/种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 60 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径（fatal error 现场） |

## 失败判读

- 进程崩溃（`found bad pointer in Go heap` / `pointer to free object` / `marked free object`）：**内联后临时槽未零化/栈图漏标**，某 gate GC 扫到脏槽——直接 FAIL（run.sh 按非零退出 + crash 文件判定）；
- `canary mismatch` / `nil *node`：对象被提前回收或复用（槽已写却不标活）——**确定性 UAF**；
- `inline=... noinline=... want=...` 失配：内联路径与对照路径结果不一致（参数/结果槽损坏）；
- `no worker progress`：watchdog 超时（GC 卡死/窗口饿死），附全栈；
- `goroutines baseline ... leak`：收尾 goroutine 泄漏；
- `node size=... want=32`：场景自身结构退化（仅 preflight）；
- 只在 `window` 失败：漏标/并发窗口；`clobberfree` 失败：复用/释放后写。

## 运行

```bash
SUITE=stress FILTER=v08 STRESS_SECONDS=3 PROFILES=soak,window REPEAT=1 TIMEOUT=180 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
SUITE=stress FILTER=v08 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=10 PROFILES=base,clobberfree REPEAT=1 TIMEOUT=300 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
SUITE=stress FILTER=v08 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 BUILD_FLAGS=-race PROFILES=base REPEAT=1 TIMEOUT=400 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
```

## 来源

- `docs/research/stress_batch8_design.md` v08 条目（内联边界临时槽）；
- `stress/y09_param_slot_dirty`（形态 A 内联参数槽、取址导出强制栈槽、dirtyRec/victimRec 同型下降手法）；
- `stress/y01_anon_ret_dirty_slot` / `stress/g01_goret_dirty_slot`（脏栈制造 + 深度抖动）；
- `issue/issue2.md` §2.1（脏栈制造）、§4（缺陷闭环四条件）。
