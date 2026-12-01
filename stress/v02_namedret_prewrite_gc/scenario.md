---
id: v02_namedret_prewrite_gc
priority: P0
covers: [L17, L18]
requires: []
default_seconds: 60
max_workers: 16
---

# 场景

命名结果槽——首个 safepoint 前从未写入。g-series（g01/g03）是"defer 写入后"；本场景是**"从未写"路径**——函数体先 GC 若干次（命名结果槽入口零化必须在首个 safepoint 前完成），再 panic 或 return：

- **panic 路径**：`func f(seed) (r *node, b Big, s string, sl []*node)` 先 `gcGate()×3` 再 `panic(vPanic)`；defer 内 recover 后读取 r/b/s/sl——**必须全部是零值**（r==nil、Big 指针字段全 nil、s==""、sl==nil）——槽未清零（脏值泄漏）即现形；
- **部分写入变体**：用 `(r+seed)` 奇偶分支——偶分支先写 r 再 GC 再 panic（r 已写、b/s/sl 未写的**半写窗口**）；recover 后按分支校验 r 应非 nil 且 canary 完整 / 应 nil；
- **return 路径**：函数先 GC 再 return（不 panic）——返回值必须全零（Go 规范：命名结果入口零化，uninitialized results are zero）；
- recover 后返回前再 `gcGate()`：槽内容（含已写 r）在返回路径上仍须可扫；panic payload（vPanic code/seed）在 defer 内校验；
- 每轮 gcChurn 并行；panic 序列自身含分配/栈展开，与并发 GC 交错。

## 与 goret 根因的关系与差异

- 共同根因（issue2 族）：**栈映射把某槽标为活指针，但该槽在首个 safepoint 前未初始化**；g-series 的写入来自 defer（晚写入），本场景是"从未写"——**入口零化是唯一防线**，零化缺失无任何写入可掩盖；
- 与 g01 的差异：g01 用堆逃逸闭包经接口晚写入；本场景用 panic/recover 与普通 return，且校验点同时在 defer 内与调用方（双点校验）；
- 判据相同：官方 Go 恒 PASS；崩溃 = 编译器 bug（命名结果槽未入口清零/栈图漏标）；FAIL 零值/canary = 确定性 UAF。

## 不变量

1. panic 路径 defer 内 recover 后：r/b/s/sl 按 writeFirst 分支校验（r 非 nil+canary 或 nil；b 全零；s==""；sl==nil）；panic payload code/seed 匹配；
2. return 路径（无 panic）：调用方拿到的 r/b/s/sl 全零（r==nil、Big 指针字段全 nil、s==""、sl==nil）；
3. 每轮恰好 1 次 panic/recover（共 rounds）；recover 必须成功（recover() 返回 nil = FAIL）；
4. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished == workers`；
5. 心跳持续增长，watchdog 6 个周期无进展 → FAIL（附全栈）；
6. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
7. 最后一行 `STRESS PASS v02_namedret_prewrite_gc`——官方 Go 恒 PASS；**崩溃 = 编译器 bug**，PASS = 本轮未触发。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤16） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | 确定性 ID/种子，失败输出带出（参与 writeFirst 分支选择） |
| `STRESS_FIXED_ROUNDS` | 60 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径（fatal error 现场） |

`.skip-envs` 含 `detector`：`efence=1` 破坏同 size class span 复用语义且大量小对象必然内存爆炸，本场景判据不依赖 efence。

## 失败判读

- 进程崩溃（`found bad pointer in Go heap` / `pointer ... to unallocated span` / `found pointer to free object`）：**命名结果槽未入口清零/栈图漏标**，首个 safepoint 前的 GC 扫到脏槽——直接 FAIL；
- `未写路径命名结果槽未清零`（`Ptrs[i]=... want=nil` / `r=... want=nil` / `s=... want=""` / `sl len=... want=nil`）：槽未零化、脏值泄漏——确定性现形；
- `canary mismatch`：已写 r 在 GC/panic 往返中被破坏——确定性 UAF；
- `未触发 panic` / `payload 类型=...` / `payload canary ...`：panic/recover 机制或 payload 损坏；
- `panic/recover 路径=... want=...`：叶子会计损坏；`no worker progress`：watchdog 超时，附全栈；
- 只在 `window` 失败：漏标/并发窗口；`detector` 崩溃：释放对象被再次访问（UAF）。

## 运行

```bash
SUITE=stress FILTER=v02 STRESS_SECONDS=60 PROFILES=soak,window ./run.sh
SUITE=stress FILTER=v02 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=200 PROFILES=window ./run.sh
SUITE=stress FILTER=v02 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=20 PROFILES=base,clobberfree ./run.sh
BUILD_FLAGS=-race SUITE=stress FILTER=v02 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=5 PROFILES=base ./run.sh
```

## 来源

- `docs/research/stress_batch8_design.md` v02 条目（命名结果槽从未写路径）；
- `stress/g01_goret_dirty_slot`（命名结果槽 + 零化判据）、`stress/g03_goret_via_defer`（defer 晚写入）、`stress/u08_panic_stack_interact`（panic/recover 载体）；
- `issue/issue2.md` §4（zeroGoRetArgs 修复点：入口零化必须在首个 safepoint 前）；DIMENSIONS.md L17（栈映射）/L18（GC 生命周期与写屏障）。
