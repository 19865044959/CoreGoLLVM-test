---
id: a07_directive_matrix
priority: P0
covers: [L17, L11]
requires: [asm, amd64]
default_seconds: 60
max_workers: 8
---

# 场景

指令形态矩阵（`docs/research/audit_frontend_types.md` §11 缺口：noescape/nosplit/registerparams 零覆盖，nocheckptr 仅 5 处 incidental）。六个形态 × GC 时机（调用前 `gcGate`/调用内 GC/调用后 `gcGate`）矩阵化：

| 形态 | 指令 | 内容 |
|---|---|---|
| noescape | `//go:noescape` | asm 实现函数带 *probeObj 参数（~1KB，finalizer 探针）；asm 帧 args map（GO_ARGS）保活参数，调用 helperA07（GC×2 + 同尺寸批量分配）后读 id/v 两字段。若 noescape 被错误信任（调用方不保活 + callee args map 漏标）→ 对象调用内被回收/复用 → **finalizer 提前触发（premature）= FAIL**。kept（调用后仍读内容）+ dropped（调用后即丢引用，只信返回值 + premature 标志）两变体 |
| asm_control | 无（对照） | 与 noescape 完全同体的 asm 实现，无指令声明 |
| go_control | 无（对照） | 纯 Go 函数内 GC + 指针参数 |
| nosplit | `//go:nosplit` | 浅链 ns0→ns1→ns2→ns3→nsLeaf（非 nosplit，链截断），每层持指针参数，链内 ns2/nsLeaf 处 GC；递归 nosplit 会触发链接器 infinite cycle/792B 超限——刻意用互不相同的符号；期望结果 = id + 3×v。kept/dropped 两变体 |
| nocheckptr | `//go:nocheckptr` | unsafe.Pointer→uintptr→内部偏移（8=v 字段 / 16=pad[0]）往返 + 往返间 GC + 字段读取；指令关闭 -race 的 checkptr 插桩（本场景测运行时 GC 扫描） |
| registerparams | `//go:registerparams` | 四指针参数 + 函数内 GC（寄存器参数/假栈对象存活）；kept（4 对象全校验）/dropped 两变体 |

每形态每轮 2 次调用（12 次/轮/worker）；`premature` 计数恒 0；收尾 finalizerSanity 正向健全性（失活且不 release 的探针 finalizer 最终必然执行，20s 仅为失败上限）。

**指令可用性实测（官方 Go 1.24.1 linux/amd64）**：`//go:noescape`（需 asm 体，Go 体会被拒 `can only use //go:noescape with external func implementations`）、`//go:nosplit`、`//go:nocheckptr`、`//go:registerparams` 全部可编译并纳入矩阵；`//go:notinheap` 为 runtime 内部专用、`//go:systemstack`/`//go:nowritebarrier*` 同类，不进矩阵。

## 来源

- `docs/research/audit_based_batch.md` a07 行（frontend #3：指令只用过 3 条；noescape/nosplit/nocheckptr/registerparams 形态零覆盖）；
- `docs/research/audit_frontend_types.md` §11 特殊指令表（noescape ✗、nosplit ✗、registerparams ✗、nocheckptr 5 处）、§三 G3 候选清单；
- 手法复用 `stress/z02_uintptr_directive_forms`（指令形态矩阵 + 降级判定范式）、`stress/x09_asm_abi0_stackmap`（ABI0 汇编帧 GO_ARGS/NO_LOCAL_POINTERS 范式、BUILD_MODE=module）。

## 不变量

1. noescape/asm_control/go_control：返回值 == helperConst + id + v + x（asm）或 id + v + x（Go）；kept 变体调用后内容完整；
2. nosplit 链：结果 == id + 3×v；dropped 变体调用期间对象只由 nosplit 帧保活；
3. nocheckptr：往返结果 == 字段值 + id + v（offset 8/16 两路）；
4. registerparams：结果 == a.id + b.v + c.id + d.v + x；四对象 canary + premature 全校验；
5. **`premature` 计数恒 0**（任何参数对象在调用期间被终结 = 指令/栈图误处理 → UAF → FAIL）；
6. finalizerSanity：失活探针 finalizer 最终必然执行（正向健全性）；
7. 每形态每轮 2 次调用（会计校验）；固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished == workers`；
8. 心跳持续增长，watchdog 6 周期无进展 → FAIL（附全栈）；
9. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
10. 最后一行 `STRESS PASS a07_directive_matrix`——官方 Go 恒 PASS；崩溃 = 编译器 bug（指令处理/栈图错），PASS = 本轮未触发。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤8） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | 确定性 ID/种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 20 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径（fatal error 现场） |

## 失败判读

- `premature finalizer=N（必须恒 0）` / `参数对象在调用期间被提前终结`：**noescape 误处理/args map 漏标 → UAF**——本场景最直接判据；
- `返回值=... want=...`：调用内对象内容损坏（被回收后 clobberfree 打毒/同尺寸复用）；
- `probe canary 损坏`：kept 变体调用后对象被回收/复用；
- 进程崩溃（`found bad pointer in Go heap` / `missing stackmap` / `nosplit stack over ...`）：栈图漏标或 nosplit 帧分析错；
- `已失活 probe 的 finalizer 未执行`：终结器机制失效（环境问题而非编译器 bug，但也 FAIL）；
- `no worker progress`：watchdog 超时（GC 卡死），附全栈；
- `goroutines baseline ... leak`：收尾 goroutine 泄漏；
- 只在 `window` 失败：漏标/并发窗口；`detector` 崩溃：释放对象被再次访问（UAF）。

## 运行

```bash
SUITE=stress FILTER=a07 STRESS_SECONDS=60 PROFILES=soak,window ./run.sh
SUITE=stress FILTER=a07 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=8 PROFILES=base,clobberfree ./run.sh
BUILD_FLAGS=-race SUITE=stress FILTER=a07 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 PROFILES=base ./run.sh
```

## 已知限制

- 非 amd64 平台：`asm_amd64.s` 不参与构建（`//go:build amd64`），用 `CAPS=asm,amd64` 过滤；
- `//go:registerparams` 在 amd64 上本就是默认寄存器 ABI（指令为显式强制路径）；矩阵价值在编译器指令路径与 spill/假栈对象栈图，而非 ABI 切换。
