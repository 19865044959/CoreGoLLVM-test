---
id: c10_gc_append_selfalias
priority: P1
covers: [L13, L17]
requires: []
default_seconds: 60
max_workers: 16
---

# 场景

append 自别名就地写（go#83501/#81612 迁移）：就地 append 先写目标 slice header 再写新元素，目标恰是源 slice 自身元素时元素写覆盖刚写的 header → len/cap/内容静默错；连续 `&s[i].F` 复用 memo 临时 → 第二指针别名第一。官方 1.27 已修（必全绿）；CoreGo 的 gofrontend append lowering 独立实现若未修 → FAIL。

形态（每 worker 独立 seed，每轮覆盖）：

目标 slice = 自身元素截断后 append（header 先写/元素写覆盖自别名）；跨元素展开（`s[i] = append(s[i], s[j]...)`）；指针元素就地 append + GC 注入；连续 `&s[i].F` 字段地址断言不别名（#81612）。

## 来源 issue

- [go#83501 in-place append header first](https://github.com/golang/go/issues/83501)
- [go#81612 &slice[i].Field memo 别名](https://github.com/golang/go/issues/81612)
- 调研：`docs/research/search_gc_uaf.md` 条目 9/10、`docs/research/stress_batch9_design.md` c10

## 不变量

1. formT：自别名 append 后 len/content 正确（header 未被元素写覆盖）；
2. formA：跨元素展开后内容正确（求值序正确）；
3. formE：指针元素 append 跨 GC 内容完整；
4. memoAlias：不同字段地址必不等且各自解引用 canary 正确；
5. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished`；总轮数 > 0；
6. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
7. 末行 `STRESS PASS c10_gc_append_selfalias`。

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

- `自别名 append 后 len/content 错`：header 先写被元素写覆盖（#83501）；
- `字段地址别名`：memo 临时复用（#81612）。
