---
id: v04_slot_reuse_unzeroed
priority: P0
covers: [L17, L11]
requires: []
default_seconds: 60
max_workers: 16
---

# 场景

槽复用后未清零。goret 是"入口未清零"，本场景是**"复用后未清零"**——同一函数内两个生命周期不重叠的局部共享一个栈槽（编译器槽复用；默认优化下大概率复用同一槽，禁用优化会退化为栈上两个槽——**不依赖特定复用，只是提高命中概率**）：

- **数组槽**：`if cond { var a [8]*node; fill(a); consume(a); /* a 死亡 */ } gcGate(); { var b [8]*node; gcGate()（写前 GC：复用槽上旧 a 残留指针被扫 = 命中窗口）; 写一半字段; gcGate()（半写扫描） }`——b 未写字段必须零；
- **大结构槽**：两个 Big（264B）局部复用——写前 `checkZeroBig`（指针字段必须 nil），半写后已写字段 canary + 未写字段零值；
- **interface/slice 槽**：`any` / `[]*node` 局部复用——写前必须 nil 接口 / nil 切片；
- **循环迭代间复用**：循环体每轮重新声明的 `[8]*node` 跨迭代复用同一栈位，每轮写前 GC——上一轮旧值（已死）被扫；
- `doA` 用 `r%2` 分支：a 存在/不存在两条路径都跑到（b 槽旧内容不同）；
- 每轮 gcChurn 并行（写前/半写窗口与并发 GC 交错）；window profile（STW+checkmark）必跑为放大器。

## 与 goret 根因的关系与差异

- 共同根因（issue2 族）：**栈映射把某槽标为活指针，但该槽在首个 safepoint 前未初始化**；goret 是入口未清零，本场景是**槽复用后未重新初始化**（复用逻辑跳过零化）；
- 与 y06_stackobj_reuse 的关系：y06 打对象内字段复用；本场景打**栈帧槽**复用（[8]*node 数组、大结构、接口/切片头、跨循环迭代）；
- 判据相同：官方 Go 恒 PASS（局部声明即零化）；崩溃 = 编译器 bug；FAIL 零值/canary = 确定性 UAF。

## 不变量

1. b 写前 GC 后：b 未写字段必须零值（`b[i]==nil`、Big 指针字段 nil、`any==nil`、`[]*node==nil`）——槽复用跳过零化即现形；
2. b 半写 GC 后：已写字段 canary 完整、未写字段仍零值；
3. 循环每轮写前 GC 后：本轮 v 全零；写后 GC 后：v 全字段 canary 完整；
4. doA 两条分支都跑到（r%2）；每轮 5 个槽复用站点（arr/big/iface/slice/loop，共 5×rounds）；
5. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished == workers`；
6. 心跳持续增长，watchdog 6 个周期无进展 → FAIL（附全栈）；
7. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
8. 最后一行 `STRESS PASS v04_slot_reuse_unzeroed`——官方 Go 恒 PASS；**崩溃 = 编译器 bug（复用槽未清零 + 栈图标活 → 旧 a 的残留指针被当活指针扫）**，PASS = 本轮未触发。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤16） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | 确定性 ID/种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 60 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径（fatal error 现场） |

`.skip-envs` 含 `detector`：`efence=1` 破坏同 size class span 复用语义且大量小对象必然内存爆炸，本场景判据不依赖 efence。

## 失败判读

- 进程崩溃（`found bad pointer in Go heap` / `pointer ... to unallocated span` / `found pointer to free object`）：**复用槽未清零且栈图标活**——写前 GC 扫到旧 a 的残留指针（a 的节点已回收 = 悬挂）——直接 FAIL；
- `复用槽未清零，残留旧值指针`（`b[i]=... want=nil` / `Ptrs[i]=...` / `b=... want=nil`）：零化被跳过、脏值泄漏——确定性现形（非崩溃形态）；
- `canary mismatch` / `nil *node`：已写字段被破坏——确定性 UAF；
- `槽复用站点=... want=...`：站点会计损坏；`no worker progress`：watchdog 超时，附全栈；
- 只在 `window` 失败：漏标/并发窗口；`detector` 崩溃：释放对象被再次访问（UAF）。

## 运行

```bash
SUITE=stress FILTER=v04 STRESS_SECONDS=60 PROFILES=soak,window ./run.sh
SUITE=stress FILTER=v04 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=200 PROFILES=window ./run.sh
SUITE=stress FILTER=v04 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=20 PROFILES=base,clobberfree ./run.sh
BUILD_FLAGS=-race SUITE=stress FILTER=v04 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=5 PROFILES=base ./run.sh
```

## 来源

- `docs/research/stress_batch8_design.md` v04 条目（槽复用后未清零）；
- `stress/w05_goto_cfg_zero_point`（zero-point 支配 safepoint）、`stress/y06_stackobj_reuse`（复用未清零同族）、`stress/x02_localarray_liveness`（栈局部 liveness）；
- `issue/issue2.md` §4（槽未初始化/复用后未重新初始化 × 栈图描述 × 窗口扫描）；DIMENSIONS.md L17（栈映射）/L11（编译期优化：槽复用/零化消除）。
