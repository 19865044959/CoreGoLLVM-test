---
id: c06_gc_cas_retry_reg
priority: P0
covers: [L02, L07, L18]
requires: [reflect]
default_seconds: 60
max_workers: 16
---

# 场景

CAS 重试 comparand/结果寄存器窗口（.NET#135525 迁移，**b12 命中面纵深**）：LL/SC CAS 重试标签处 comparand 未报活 → GC 落重试窗口 → comparand 被回收 → 重试用陈旧值/结果解引用崩溃。b12 已验证 atomic 结果寄存器窗口在 CoreGo 上命中（Swap 族）；本场景把 CAS 重试循环打到最深。

形态（每 worker 独立 seed，每轮覆盖）：

共享槽 CAS 失败重试循环（comparand 每轮从槽重读、仅存寄存器）+ 重试间 GC；CAS 失败路径 comparand 跨 GC 存活（重试标签形态）；Swap/Load 结果立即 GC；Treiber 链 CAS + 中间 GC；私有槽 Swap 丢弃窗口。

## 来源 issue

- [.NET#135525 LL/SC CAS 重试标签丢 comparand GC root](https://github.com/dotnet/runtime/issues/135525)
- [.NET#133843 Interlocked.Exchange 后寄存器 GC root 缺失](https://github.com/dotnet/runtime/issues/133843)（b12 命中面）
- 调研：`docs/research/search_jit_gc_bugs.md` U1、`docs/research/stress_batch9_design.md` c06

## 不变量

1. CAS 结果（old）解引用 canary 完整——任何路径结果/comparand 漏扫 → 对象回收 → 失配/崩溃；
2. CAS 推进计数守恒（固定轮数时 = 轮数 × worker）；
3. -race 干净（全部共享状态只经原子操作）；
4. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished`；总轮数 > 0；
5. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
6. 末行 `STRESS PASS c06_gc_cas_retry_reg`。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤16） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | canary/路径种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 32 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

## 失败判读

- `结果指针为 nil/解引用失配`：CAS 结果/comparand 寄存器窗口漏扫（.NET#135525/#133843 同族，b12 命中面纵深）；
- CAS 计数不守恒：重试语义被破坏。
