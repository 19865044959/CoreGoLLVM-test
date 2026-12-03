---
id: a08_gfree_stack_pool
priority: P1
covers: [L04, L17]
requires: []
default_seconds: 60
max_workers: 16
---

# 场景

gFree 栈池尺寸类复用风暴（audit_based_batch #a08，runtime_core C-2 #6）。按栈深分组的 goroutine 创建/退出风暴：浅（1 帧，约 2KB 栈类）/中（64 帧，约 8KB）/深（512 帧，约 64KB）/更深（2048 帧，约 256KB）四组按确定性洗牌顺序交错 spawn；每轮收齐后**立刻再创建同尺寸组**（刚退出的栈段按尺寸回收到不同 gFree 桶，同桶复用）。持续 GC churn（含 GOMAXPROCS=1 下 Gosched+Sleep 防洪）让栈回收/收缩时机随机；每第 8 个 goroutine 在满深栈底触发 `runtime.GC()`（整个满深栈被扫）。

每个 goroutine：进入时把堆 canary 指针（`v == nodeMagic(seed,id)` 的 node + 副节点）写进多层栈帧，退出前在入口/栈底/出栈中点/最外 2 帧/defer 退出窗口五段校验，然后经 channel 交回父侧；父侧在 goroutine **已退出**（栈可能已被回收复用）后再次校验。任何 canary 失配 = 栈扫描/copystack/栈段复用 UAF 当场现形。

与 u07 的分工：u07 是固定浅深（数百/轮）短 goroutine 翻腾（stackpool 缓存复用窗口）；本场景按**深度分组交错**逼出 gFree 栈段**尺寸类**复用（z06 曾在 cgo 路径命中同族"扫描已复用栈段"缺陷，这里是纯 Go 路径）。

## 不变量

1. 每个 node 的 `v == nodeMagic(seed,id)`（goroutine 内五段 + 父侧 after-exit 六处校验），任何失配立即 FAIL；
2. 每轮父侧恰好收齐 `perRound=46` 个节点：id 落在本轮区间且两两不重复，各组数量恰为 32/8/4/2；
3. 每组全局 `spawned == finished`；`received == 总 spawned`；`started == done == workers`（有 goroutine 卡在退出路径即失败）；
4. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮，每组 `spawned == groupCount × rounds × workers`；
5. 峰值并发 `peakG >= perRound`（gate 同时放行保证）；
6. 探针（每第 4 个 goroutine 的 node 注册 AddCleanup）：goroutine 退出且父侧丢引用后**必须可回收**——quiesce 阶段轮询主动 GC，全部 fire（陈旧栈引用会阻止回收 → FAIL）；
7. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
8. 最后一行 `STRESS PASS a08_gfree_stack_pool`。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤16） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | canary 种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 16 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

每轮每 worker 的 spawn 构成为编译期常量（浅 32/中 8/深 4/更深 2）；组内顺序每轮确定性洗牌（seed+round）。

## 失败判读

- `canary mismatch ... v=... want=...`：对象内容损坏（UAF/栈扫描漏标）——`phase=unwind|exit|after-exit` 失配指向栈回收/复用窗口，`deep` 指向满深栈扫描，`entry` 多为逻辑错误；
- `nil *node`：指针被清空或对象被回收；
- `duplicate id` / `id=... out of round range`：goroutine 交回重复或错误对象；
- `group=... got=... want=...`：组守恒破坏（有 goroutine 未走完退出路径）；
- `spawned=... finished=...`：退出风暴中有 goroutine 卡死；
- `probe objects not collectable`：退出后对象仍被（陈旧栈引用）保活——gFree 复用路径漏扫描的直接信号；
- `peak concurrency too low`：gate 未生效（场景自身退化）；
- `phase=watchdog`：心跳停滞（无进展），附全栈；
- `goroutine leak`：收尾 goroutine 未回基线；
- 只在 clobberfree/soak 下失败：典型的栈段复用/栈扫描 UAF；base 也失败多为场景逻辑或探针错误。

## 运行

```bash
SUITE=stress FILTER=a08 STRESS_SECONDS=60 PROFILES=soak,soak-single ./run.sh
SUITE=stress FILTER=a08 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=10 PROFILES=base,clobberfree ./run.sh
BUILD_FLAGS=-race SUITE=stress FILTER=a08 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 PROFILES=base ./run.sh
```
