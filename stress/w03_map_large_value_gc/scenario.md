---
id: w03_map_large_value_gc
priority: P0
covers: [L13, L18, L05]
requires: []
default_seconds: 60
max_workers: 16
---

# 场景

`map[int64]BigVal` 大值类型的长跑压力。值类型固定为：

```go
type BigVal struct {
    a   [4]*node
    s   string
    b   [4]*node
    pad [8]uint64
    sl  []*node
}
```

实测 168B（preflight 断言 >128B），指针位置分散在头部、中部与尾部，迫使 map 桶使用大值位图/gcprog，并在插入时经 `typedmemmove` 按值拷贝进桶（伴随写屏障）。

每个 worker 独占一张 map（分片、无锁，避免同一 map 的并发写）。阶段：

1. **增长**：插入到 `STRESS_MAP_MAX`（默认 1<<18），触发多次桶扩容与桶内大值搬移；每 1024 次插入立即读回当前键校验全部字段；每 16384 次插入显式 `runtime.GC()`（与插入交错）。
2. **遍历 + GC**：两轮 `runtime.GC()` 夹着两次 map range，每 97 项抽样校验（多个 worker 的遍历与独立 GC churn 并发）。
3. **删除一半**：删除所有偶数键（墓碑/清理路径），校验 `len == mapMax/2`，GC。
4. **重插**：在 `//go:noinline` 的 `reinsertYoung` 内为本轮新分配 young 节点/slice 池，用它们重插偶数键（老 map 桶写 young 指针 → 写屏障）；返回后该池只能经 map 桶里的值存活。
5. **再 GC + 全量抽样**：`runtime.GC()` 后 map range 每 97 项校验；再 GC 一遍复验。校验 `a/b` 指针、`string` 内容、`pad`、以及桶内 slice header 长度和 3 个元素。

轮次循环 3–5 部分；时间模式跑到 deadline，固定模式每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮。

来源：`go/src/runtime/map.go`（桶扩容/typedmemmove）、`go/src/runtime/mgcmark.go`（大值 gcprog/桶位图）、`stress/n02_map_table_churn`（map 翻腾骨架）、`stress/y07_typedmemmove_gc`（按值搬运探针）。

## 机制空白

现有 n02/y07 的 map 元素是小值或 `*node`；本场景专打 **>128B 大值类型的桶扫描与搬移**：

- 桶内大值 `typedmemmove` 期间的写屏障与 GC 并发；
- 桶位图对分散指针位（`a`/`b`/`sl`）的精确扫描；
- 桶内 `string`/`slice` header 的扫描与 backing 生命周期；
- 删除一半后的墓碑/清空路径，以及重插时老桶 → young 对象的 old→young 写屏障（young 池仅经 map 存活）。

## 不变量

1. 每个阶段的 map 项数正确（增长后/重插后 `mapMax`，删除后 `mapMax/2`）；
2. 所有抽样读回的 `BigVal`：`a[0..3]`/`b[0..3]` 非 nil 且 `id` 等于确定性公式、`v == nodeMagic(seed,id)`、`tag` 与池一致；
3. `s == valString(k, poolTag)`（old/young 字符串不同，防止跨池值混用）；
4. `pad[j] == padWord(seed,k,j)` 全部 8 个；
5. `sl` 长度 3，三个元素的池/ID/canary 与公式一致（桶内 slice header 扫描）；
6. 重插后经过两次 GC，young 节点与 slice backing 仍可经 map 桶中的值读到且内容正确；
7. 固定模式每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮，`started == finished`；
8. 收尾 quiesce 后 goroutine 回基线（+4 容差）；末行 `STRESS PASS w03_map_large_value_gc`。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 2 | worker 数（≤16，每 worker 一张满尺寸 map） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | 随机/ID 种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 8 | `seconds=0` 时每 worker 的删除/重插循环轮数 |
| `STRESS_MAP_MAX` | 262144（1<<18） | 每 worker map 项数（自测可用 16384 加速） |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

## 失败判读

- `canary mismatch ... id=... want=...`：节点被回收/复用（桶扫描漏扫、写屏障漏标或 UAF）；重点看 `phase=insert-readback|reinsert-readback|range|post-gc|final`；
- `nil *node`：桶内指针被清空或 young 对象被过早回收；
- `slice len=... want=3` / `sl canary`：桶内 slice header 或其 backing 扫描错误；
- `string canary` / `pad[...]`：大值拷贝错位或被写脏（typedmemmove/桶位图问题）；
- `len=... want=...`：删除/重插阶段 map 结构状态错误；
- `无 worker 进展`：watchdog 超时（插入或 GC 卡死），附全栈；
- `goroutines baseline ... leak`：收尾 goroutine 泄漏；
- `BigVal size=... want >128`：场景自身退化（仅 preflight）；
- 只在 clobberfree/soak 下失败：UAF/漏标；base 也失败多为桶搬移或公式逻辑错误。

## 运行

```bash
SUITE=stress FILTER=w03 STRESS_SECONDS=60 PROFILES=soak,soak-single ./run.sh
SUITE=stress FILTER=w03 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=10 PROFILES=base,clobberfree ./run.sh
SUITE=stress FILTER=w03 STRESS_SECONDS=3 STRESS_MAP_MAX=16384 PROFILES=soak,window ./run.sh
```
