---
id: c09_gc_wb_flag_window
priority: P1
covers: [L18, L17]
requires: []
default_seconds: 60
max_workers: 32
---

# 场景

写屏障标志 load/test 抢占窗口（go#83238 迁移）：WB 标志 load 与其 test 之间是异步抢占点——preempt 落此并等 GC 周期后恢复 → 用旧标志值做**无屏障** store → 可达 young 对象被回收。官方 amd64 免疫；CoreGo 后端若把 WB 拆成 load/test 两指令（gofrontend 前端插入 WB 的独立实现面）→ 差分面。

形态（每 worker 独立 seed，每轮覆盖）：

老年代大对象数组晋升后，worker 循环向其中写 young canary 指针（经典 old→young WB 写）+ 紧循环（异步抢占频繁）+ gcChurn；每轮 GC 后读回 young 内容；高频写+各自立即 GC 把窗口压缩到 load/test 之间。

## 来源 issue

- [go#83238 WB 标志 load/test 抢占窗口](https://github.com/golang/go/issues/83238)
- 调研：`docs/research/search_gc_uaf.md` 条目 8、`docs/research/stress_batch9_design.md` c09

## 不变量

1. wbHotLoop：WB 写后 GC，young canary 完整（屏障跳过 → young 被回收）；
2. wbStorm：同 young 多槽写跨 GC 后完整；
3. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished`；总轮数 > 0；
4. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
5. 末行 `STRESS PASS c09_gc_wb_flag_window`。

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

- `young 被回收（WB 标志窗口跳过屏障，#83238）`：WB 标志 load/test 非原子序列被抢占 → 无屏障 store（官方 amd64 免疫；CoreGo 后端/gofrontend 拆指令面）。
