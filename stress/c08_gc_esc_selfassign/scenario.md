---
id: c08_gc_esc_selfassign
priority: P0
covers: [L11, L17]
requires: []
default_seconds: 60
max_workers: 16
---

# 场景

逃逸分析 self-assign retarget 误判（go#83504 迁移）：逃逸分析把 `b.buf = b.buf[:]` 判为 no-op self-assign，忽略同一 multi-value 赋值里闭包 retarget 把 b 改指全局对象 → 切片 backing 留在栈上 → 全局经悬空指针读坏数据。官方 1.24 已修（必全绿）；CoreGo 的 gofrontend 逃逸分析独立实现若未修 → FAIL。

形态（每 worker 独立 seed，每轮覆盖）：

`b.buf = b.buf[:]` 纯 self-assign + GC + 读回（backing 必须有效）；多值赋值句内闭包 retarget b→global（#83504 完整形态，retarget 后经 global 读 canary + 二次 GC 校验）；连续 self-assign 链 + GC 穿插。

## 来源 issue

- [go#83504 escape self-assignment multi-value retarget](https://github.com/golang/go/issues/83504)
- 调研：`docs/research/search_gc_uaf.md` 条目 3、`docs/research/stress_batch9_design.md` c08

## 不变量

1. self-assign 后 backing 内容跨 GC 完整（逃逸误判 → 栈上 backing → 悬空）；
2. multiRetarget：global.buf = 闭包内新 backing（堆），跨 GC 内容完整；b.buf 语义正确；
3. assignChain：链式 self-assign 每步跨 GC 内容完整；
4. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished`；总轮数 > 0；
5. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
6. 末行 `STRESS PASS c08_gc_esc_selfassign`。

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

- `backing 悬空/失配`：逃逸分析把 self-assign 判 no-op 且忽略 retarget → backing 留栈 → 悬空读（#83504 同族）。
