---
id: w04_megaframe_growth
priority: P0
covers: [L04, L17, L05]
requires: []
default_seconds: 60
max_workers: 8
---

# 场景

MB 级帧栈复制：把 **单帧 8MB 的栈上指针数组** 从最小栈一路撑到超大型 morestack，并在增长后的帧里做稀疏指针赋值、深递归二次复制、帧内 GC 栈扫描、全量稀疏校验。

每轮（2–4 层 `mega` 递归，每层一个 ~8MB 帧）：

1. 在一个**全新 goroutine**（初始栈 ~8KB）里调用 `mega`——函数 prologue 立即为 ~8MB 帧触发超大型 `morestack`，runtime 必须把原栈整体搬到新栈；
2. **增长之后**在帧内稀疏赋值：默认 4MB 激活范围内每 4096 个指针槽放一个 `node`（共 128 个），其余槽保持 nil；`node.v/id/tag` 是确定性 canary，`next` 串成 chunk 内逆序链；
3. 帧内调用 `deepSpine`（默认 1024 层 × 8KB 帧 ≈ 8MB）再触发一次整栈增长/复制——此时下方还压着各层 `mega` 帧；
4. 递归下一层 `mega`（又一次 8MB 级 morestack）；
5. 帧内 `runtime.GC()`：栈扫描必须遍历这 50 万个指针槽（默认激活 25 万），只把稀疏非 nil 槽当根；
6. GC 后逐 chunk 全量校验：采样槽必须是非 nil 且 `v/id/tag/next` 全部正确，非采样槽必须仍为 nil；
7. 叠满 `depth` 层后逐层返回，每层再校验一次并累加 checksum；一轮结束 goroutine 退出，整块大栈释放；每 2 轮 `debug.FreeOSMemory()`（GC + scavenge），再用新的小栈 goroutine 做一次 `mega` 验证收缩/再增长路径。

独立 `gcChurn` 持续分配 + `runtime.GC()`；`STRESS_WORKERS` 个 worker 并行（默认 2，避免多个 8MB 帧链并发 OOM）。`debug.SetMaxStack(1<<30)` 防意外。

## 帧大小方案（重要）

Go 1.24 编译器 `ir.MaxStackVarSize = 128KB`：单个大于 128KB 的局部变量会被 escape 分析判定 "too large for stack" 并**挪到堆**（实测 `var slots [1<<19]*node` 编译期即 `moved to heap: slots`，`[1<<18]`、`[1<<19]`、`[1<<20]` 均如此）。因此不能直接声明一个 MB 级数组来得到 MB 级栈帧。

本场景采用**常量数组分块拼帧**：

- 64 个 `var aN [1<<14]*node`（每个正好 128KB，低于限制），再加一个 `[64][]*node` 的 slice 表把它们视为 64 个 chunk；
- 64 chunk × 128KB = **8MB 常量栈帧**（`go build -gcflags='-S'` 可见 `mega` 的 `SUBQ $8390248, SP`），整个帧仍在栈上，数组未被挪到堆；
- `STRESS_FRAME_MB` ∈ {1,2,4,8} 控制**激活范围**（8 chunk/MB，即前 131072×N 个指针槽）：默认 4MB → 32 chunk、128 个稀疏对象；帧本身恒为 8MB，保证每一层都触发 MB 级 morestack/整栈复制。这是 "MB 级帧" 的实验目的；bit 范围只是每轮工作量的缩放旋钮。

每轮使用全新 goroutine 而非复用 worker 栈，保证每轮的第一次 `mega` 都从 ~8KB 栈开始、必然发生超大型 morestack；返回后 goroutine 退出即归还大栈，`FreeOSMemory` 再做 GC/scavenge。

## 机制空白

现有场景最大帧为 s03 的 64KB（`[8192]*node`）。本场景覆盖：

- 单帧 8MB（128 倍于既往）时 `runtime.morestack`/`newstack` 的整栈复制与栈指针调整；
- 栈上 **50 万个指针槽** 的 stack map 与 GC 栈扫描（绝大多数为 nil 的稀疏指针图）；
- 超大型帧在多层递归下的连续增长/复制（每层 8MB，复制时旧栈 + 新栈并存）；
- 深递归 `deepSpine` 在大帧下方再次触发复制；
- 栈释放、`FreeOSMemory` 后再次从最小栈增长；
- 帧内稀疏对象经栈根保持存活（漏扫 → 对象被回收 → canary 失配）。

## 不变量

1. 每层 `mega` 激活范围内，采样槽（每 4096 个）恰好是非 nil 的 canary 对象，`v/id/tag` 与 `next` 逆序链全部正确；其余槽全为 nil；
2. 每层帧内 GC 后上述校验全部通过（morestack 复制与 stack map 扫描均未破坏指针）；
3. `deepSpine` 每层递归返回后其 2 个指针槽内容仍正确；
4. `mega` 返回值等于 `expectedMega`（各层帧 checksum + 各层 spine checksum 的确定性和）；
5. 收缩路径：`FreeOSMemory` 后用新 goroutine 再做一层 `mega`，checksum 仍正确；
6. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished`；
7. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
8. 最后一行 `STRESS PASS w04_megaframe_growth`。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 2 | worker 数（≤8；每个 worker 每轮持有一条 8MB×depth 的栈链） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | 种子（failing 输出带出；帧内容本身由 seed 决定） |
| `STRESS_FIXED_ROUNDS` | 8 | `seconds=0` 时每 worker 轮数 |
| `STRESS_FRAME_MB` | 4 | 激活范围 1/2/4/8 MB（小数/非法值回落 4）；帧恒为 8MB |
| `STRESS_SPINE_DEPTH` | 1024 | 中途深递归层数（64–4096），每层 8KB 帧 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

## 失败判读

- `非采样槽位非 nil，帧内稀疏指针图损坏`：morestack 复制或 GC 栈扫描把零值槽/相邻槽写脏；
- `canary 失配 (... v=... want=...)`：采样槽指针被覆写，或对象被错误回收/复用（UAF）；重点看 `phase=post-gc`；
- `采样对象 next 链损坏` / `chunk 首槽 next 非 nil`：帧内指针槽指向了错误对象；
- `深递归帧指针槽 ... 损坏`：`deepSpine` 帧在二次增长后内容错乱；
- `checksum=... want=...`：某一层对象图整体丢失（漏扫/漏拷贝）；
- `post-shrink checksum`：`FreeOSMemory` 后的再增长路径损坏；
- `no worker progress`：watchdog 超时（大帧复制/GC 卡死），附全栈；
- `goroutines baseline ... leak`：收尾 goroutine 泄漏；
- 只在 window（GOGC=off、GOMAXPROCS=1、gcstoptheworld=2）下失败：与 STW/栈复制窗口相关；base 也失败多为帧/校验逻辑问题。

## 运行

```bash
SUITE=stress FILTER=w04 STRESS_SECONDS=3 PROFILES=soak,window REPEAT=1 TIMEOUT=180 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
SUITE=stress FILTER=w04 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=10 PROFILES=base,clobberfree REPEAT=1 TIMEOUT=240 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
SUITE=stress FILTER=w04 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 BUILD_FLAGS=-race PROFILES=base REPEAT=1 TIMEOUT=400 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
# 放大帧范围 / 深递归
STRESS_FRAME_MB=8 STRESS_SPINE_DEPTH=2048 SUITE=stress FILTER=w04 STRESS_SECONDS=10 PROFILES=soak ./run.sh
```

## 来源

- `go/src/runtime/stack.go`（`newstack` / `copystack` / `shrinkstack`）、`go/src/cmd/compile/internal/ir/cfg.go`（`MaxStackVarSize = 128KB`）、`go/src/cmd/compile/internal/escape/utils.go`（`too large for stack`）
- 既有最大帧 `stress/s03_stack_churn_soak`（64KB，`[8192]*node`）；第六批设计 `docs/research/stress_batch6_design.md` w04
