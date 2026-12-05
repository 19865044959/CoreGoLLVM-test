---
id: b09_gc_hiter_map_iter
priority: P0
covers: [L13, L17, L18]
requires: []
default_seconds: 60
max_workers: 16
---

# 场景

map 迭代器 hiter 栈槽生命周期（search_based_batch #b09，go#9384/#20029）：

- **go#9384**：hiter 在栈上，迭代体内首行分配（`makemap`）触发的 GC 扫到 hiter 槽的第二字 `it.value`——若该字含陈旧/未初始化指针（旧 map 桶）→ `garbage collector found invalid heap pointer`；
- **go#20029**：歧义存活的内层 range hiter 在 VARKILL 处未清零（`continue outer` 破出），循环底的 GC 扫陈旧迭代器字段 → 扫已释放的 map。

六形态（全部合法程序，stock 全绿；崩溃即命中）：

a) **迭代体首行分配 + GC**（9384）：`for k, v := range m { tmp := make(map...) ; runtime.GC() }`——hiter 槽在迭代中被扫；迭代前同帧铺死指针（死引用脏槽预热，双方向探针：liveness 误标死槽 live 或 hiter 清零不全都会被 GC 扫到）；
b) **迭代 + 写并存**：迭代 mAlt 同时向另一个 map mWrite 写（仅写同一 map 才 panic，此形态合法），每 8 键 GC；写后逐键验证指针同一性 + canary；
c) **迭代中 delete 当前 key**（Go 允许）：每删一 key 校验其 v，终验 map 空；
d) **嵌套迭代**（两层 hiter 栈槽同活）：外层 map 迭代内层 map 迭代 + 周期 GC；另含 20029 的 `continue outer` 破出 + 循环底/循环后 GC 形态（map 恒含 key 5，破出恒触发）；
e) **收集到全局**：迭代体把 k/v 指针收集到逃逸切片，期间周期 GC，收后 final GC 再逐一校验。

每轮换图：上一轮的旧 map 桶成为垃圾（陈旧 hiter 槽的潜在目标）；全图终验逐键 id/canary 对应；`-race` 干净（每 worker 私有图与收集切片，无共享可变状态）。

来源：go#9384（runtime，2014，Google 内部程序现场）、go#20029（cmd/compile liveness，fixedbugs/issue20029.go，2017）。

## 不变量

1. 六形态迭代次数确定：`mapN=64`、`nestOut×nestIn=128`、20029 破出恒 4；
2. 迭代后 map 内容正确：mWrite 与源图逐键指针同一性 + canary；删除形态终验 map 空；全图/嵌套图逐键 `id == idFrom(r,k)` 且 canary 正确；
3. 收集切片的全部指针在收后 final GC 复核 canary 正确；
4. 换图后旧图（mAlt）仍逐键正确（陈旧 hiter 槽不得破坏旧图内容）；
5. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；迭代形态计数 `iterCount == 5×formReps×fixed×workers`；`started == done == workers`；
6. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
7. 最后一行 `STRESS PASS b09_gc_hiter_map_iter`。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤16）；各持私有图 |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | canary 种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 32 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

每轮每 worker：`formReps=3` × 5 形态；GC churn goroutine 持续叠加并发 GC。

## 失败判读

- 崩溃（`invalid heap pointer` / `found pointer to free object` / `bad pointer`）：陈旧/未清零 hiter 槽被 GC 扫描（9384 面）、VARKILL 未清零（20029 面）或死槽被误标 live——**即命中**（window/gccheckmark 下最敏感）；
- `canary mismatch ... v=... want=...`：迭代机制损坏值指针（`body.firstline|iter.write|del.current|nested|collect.*` 指明形态）；
- `nil *mnode`：迭代值/收集指针被清空或对象被回收；
- `dst[%d]=%p want src=%p`：迭代+写并存路径写错指针；
- `map not empty after delete-current`：delete 形态未删净；
- `breaks=... want=4`：20029 破出形态计数异常；
- `m[%d].id=... want=...`：全图终验 id 对应失败（图内容被破坏）；
- `phase=watchdog`：心跳停滞（无进展），附全栈；
- `goroutine leak`：收尾 goroutine 未回基线；
- 只在 clobberfree/soak/window 下失败：hiter 槽扫描 UAF；base 也失败多为场景逻辑错误。

## 运行

```bash
SUITE=stress FILTER=b09 STRESS_SECONDS=60 PROFILES=soak,soak-single ./run.sh
SUITE=stress FILTER=b09 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=8 PROFILES=base,clobberfree ./run.sh
BUILD_FLAGS=-race SUITE=stress FILTER=b09 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 PROFILES=base ./run.sh
```
