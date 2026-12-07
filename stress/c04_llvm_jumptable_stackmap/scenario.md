---
id: c04_llvm_jumptable_stackmap
priority: P1
covers: [L17, L11]
requires: []
default_seconds: 60
max_workers: 32
---

# 场景

LLVM 层跳转表目标 pcdata 条目（SpiderMonkey#825966 迁移，U7）：分支目标（switch 跳转表目标）处没有 safepoint/栈图条目 → GC 落该 PC 用错映射 → 扫到垃圾/错值。官方 Go 跳转表 pcdata 完整必全绿；CoreGo 条目缺失/错位 → FAIL。

形态（每 worker 独立 seed，每轮覆盖）：

密集 64-case switch（编译为跳转表）+ 每 case 持 canary 指针 + case 入口紧邻 GC；default 目标边界持针 + GC；跳转表 case 内深帧递归 + GC；外层跳转表 × 内层稀疏 switch（二分树）嵌套 + GC 落在内外切换处。

## 来源 issue

- [SpiderMonkey#825966 分支目标未标 safepoint](https://bugzilla.mozilla.org/show_bug.cgi?id=825966)
- 调研：`docs/research/search_jit_gc_bugs.md` U7、`docs/research/stress_batch9_design.md` c04

## 不变量

1. 每 case 入口 GC 后 canary 完整（跳转表目标 pcdata 覆盖）；
2. default/边界目标持针 + GC 后 canary 完整；
3. 深帧/嵌套 switch 目标 canary 完整；
4. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished`；总轮数 > 0；
5. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
6. 末行 `STRESS PASS c04_llvm_jumptable_stackmap`。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤32） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | canary/路径种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 32 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

## 失败判读

- `canary 失配（跳转表目标 pcdata 错位）`：case 目标处栈图条目缺失/错位 → GC 用错映射（SpiderMonkey#825966 同族）；
- `边界/深帧/嵌套失配`：跳转表边界、深帧目标、嵌套 switch 目标的 pcdata 缺陷。
