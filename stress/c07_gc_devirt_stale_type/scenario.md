---
id: c07_gc_devirt_stale_type
priority: P1
covers: [L06, L17]
requires: []
default_seconds: 60
max_workers: 16
---

# 场景

devirtualization 陈旧类型（go#43292/#78404 迁移）：接口被 chan recv/select/多赋值**重赋值**后，devirt 仍按初始化时的具体类型直接调用 → 调错方法（静默错值）。官方 Go 必全绿（按当前动态类型派发）；CoreGo devirt 陈旧类型 → FAIL。

形态（每 worker 独立 seed，每轮覆盖）：

接口 chan 送/收重赋值（动态类型 A→B）→ GC → 调用 must 按当前类型派发；select 分支重赋值（缓冲预填保证 case 必走）；`i, ok = <-ch` 双返回重赋值；泛型/死分支赋值另一实现（#78404）。

## 来源 issue

- [go#43292 bad devirtualization](https://github.com/golang/go/issues/43292)
- [go#78404 泛型提升方法死分支 devirt 回归](https://github.com/golang/go/issues/78404)
- 调研：`docs/research/search_gc_uaf.md` 条目 6/7、`docs/research/stress_batch9_design.md` c07

## 不变量

1. 重赋值后调用返回**当前**动态类型的 magic（devirt 不得按初始类型）；
2. select/chan 语义正确（case 必走、类型正确）；
3. 死分支形态按实际执行路径派发；
4. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished`；总轮数 > 0；
5. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
6. 末行 `STRESS PASS c07_gc_devirt_stale_type`。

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

- `devirt 按陈旧类型派发`：重赋值后调错方法（静默错值，#43292/#78404 同族）。
