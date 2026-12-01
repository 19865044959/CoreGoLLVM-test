---
id: v05_condinit_aggregate_locals
priority: P0
covers: [L17, L11]
requires: []
default_seconds: 60
max_workers: 32
---

# 场景

goret"未初始化被扫"根因族（issue/issue2.md §2/§4：栈映射把某槽标为活指针、但该槽在首个 safepoint 前未初始化）在**局部槽**上的对应。5 种 2-3 word 聚合局部——`var s string / var sl []*node / var i any / var mp map[string]*node / var ch chan *node`——**仅当 seed 分支成立时赋值**；未赋值分支上执行 noinline `gcHelper()`（内部 `runtime.GC()`），使 zero-point 必须支配该 safepoint。

矩阵 4 种 CFG 形态 × 5 种聚合类型（每种类型一个 noinline 函数，5 个；每轮 5 种全跑、`(form,branch)` 由 seed 轮换）：

- **if/else**：else 分支 = 未赋值路径（else 内 gcHelper）；
- **if 无 else**：未赋值路径 if 体内 gcHelper，赋值在后续独立 if；
- **switch(branch)**：case 0 = 未赋值路径（case 内 gcHelper），case 1 = 赋值；
- **goto 到标签**：赋值块在 `condXAssign:` 标签后，未赋值路径 gcHelper 后 `goto condXJoin` 跳过赋值块。

join 处 `runtime.GC()` 后按分支校验：未赋值路径必须全零值（`""`/nil/nil/nil/nil）；赋值路径 canary（node magic `v==nodeMagic(seed,id)`、`id`/`tag` 精确）与内容（string 精确、chan 排空后 len==0）正确。每轮先 `dirtyAll`（noinline）用新鲜短命对象刷满同形栈帧并帧内 GC 清扫成悬挂指针——后续 cond 帧复用这些字时，未重新清零即被 gcHelper 扫描命中（崩溃）或被零值校验命中。

## zero-point 机制

- 被探缺陷：alloca 零初始化点（zero-point）未支配未初始化路径上的 safepoint——GC 栈图把"尚未赋值"的聚合槽描述为活指针，扫到陈旧栈垃圾（`found bad pointer`/`invalid pointer found on stack`/`pointer to free object` 崩溃）或后续读取非零。
- 局部在 join 处仍被读（校验调用），保证 gcHelper 的 safepoint 处槽位是"活但未初始化"。
- 8 种 `(form,branch)` 组合任意连续 8 轮全覆盖（`(r+seed)%4`、`((r+seed)/4)&1`），固定轮数 ≥8 时断言 `comboSeen==0xFF`。

## 不变量

1. 每轮 `combo=(form,branch)` 与 `(r+seed)` 派生一致；固定轮数 ≥8 时每 worker `comboSeen==0xFF`（4 形态 × 2 分支全覆盖）；
2. 未赋值路径 join GC 后：`s==""`、`sl==nil`、`i==nil`、`mp==nil`、`ch==nil`（任何非零即 zero-point 缺陷）；
3. 赋值路径 join GC 后：string 精确匹配、sl/mp/iface/chan 内 canary 节点完整、chan 排空后 len==0；
4. cond 帧内 GC 后 young 池节点完好（根 = cond 帧局部/本帧 slice）；
5. 固定模式每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮，`started==finished`；收尾 goroutine 回基线（+4 容差）；
6. 末行 `STRESS PASS v05_condinit_aggregate_locals`。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤32） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | 分支/形态/ID 种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 32 | `seconds=0` 时每 worker 轮数（≥8 时断言组合全覆盖） |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

## 失败判读

- `未赋值路径 ... 非零/非 nil (zero-point 未支配 safepoint)`：zero-point 未在未赋值路径的 safepoint 前清零该槽；
- `赋值路径 ... canary 失配/漏扫描`：已赋值聚合在 GC 后损坏（栈扫描/零化覆盖写）；
- 进程崩溃（`found bad pointer` / `invalid pointer found on stack` / `pointer to free object`）：GC 扫到未初始化活槽的陈旧垃圾——命中即失败；
- `combo coverage=...`：固定轮数下形态/分支组合未全覆盖（场景退化）；
- `无 worker 进展`：watchdog 超时，附全栈；
- `goroutines baseline ... leak`：收尾 goroutine 泄漏；
- `-race` 下失败：数据竞争（设计无共享可写状态，正常应无报告）。

## 运行

```bash
SUITE=stress FILTER=v05 STRESS_SECONDS=60 PROFILES=soak,soak-single ./run.sh
SUITE=stress FILTER=v05 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=32 PROFILES=base,clobberfree ./run.sh
BUILD_FLAGS=-race SUITE=stress FILTER=v05 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 PROFILES=base ./run.sh
```
