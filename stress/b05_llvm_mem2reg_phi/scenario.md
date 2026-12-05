---
id: b05_llvm_mem2reg_phi
priority: P1
covers: [L17, L11]
requires: []
default_seconds: 60
max_workers: 16
---

# 场景

mem2reg × lifetime phi（LLVM#191909/#224617 族）：标量/单指针局部被 PromoteMemToReg 提升时 lifetime 标记删除不当 → join 处 phi 拿到错误初值/残留值。8–16 个局部（int/uint64/`*node`/string/interface）经 if/switch 分支赋不同值，join 后 noinline GC + 全量按分支期望校验；未走分支的局部必须零值；GC 后值不变；崩溃（溢出槽扫到陈旧指针）即命中。

与 v05 差异（同族不同机制面）：v05 打"zero-point 未支配未初始化路径上的 safepoint"（栈图/清零点）；b05 打"标量提升 + phi + lifetime 标记删除"（SSA 层 mem2reg 路径）——形态同为条件初始化，但 b05 的局部全部在 join 前已按分支赋值或保持零值、不依赖未初始化窗口。

## 机制

- 被探缺陷：PromoteMemToReg 删除被提升 alloca 的 lifetime 标记时需插 `store undef` 表达"未定义初值"；实现缺陷使 phi 拿到错误初值（#191909 两轮 revert、#224617/9073b4d71 修复，Google/ROCm 下游被炸两轮）。
- gollvm 对 Go 非逃逸栈对象插 lifetime.start/end；标量/单指针局部是 mem2reg 的首要提升对象，phi 帧内的 noinline `gcHelper`（内部 `runtime.GC()`）强制把 phi 值溢出回栈槽——错值被期望校验命中、陈旧指针被 GC 扫描命中。
- 脏栈铺垫：`dirtyPhi` 用同形 12 局部刷满短命对象后帧内 GC 清扫成悬挂；phi 帧复用这些字时，被错误删除的 store/初值即暴露为垃圾。

三种 CFG 变体（每轮按 seed 轮换，任意连续 3 轮全覆盖，固定轮数 ≥3 断言全覆盖）：

- **phiIfElse**：12 个局部 × 3 路分支各赋不同值（每分支 5–7 个局部保持零值，含 3 路不同指针 phi、2 路指针 phi + 零值、单路 + 零值各形态），join 后 gcHelper + 逐局部按分支期望校验；
- **phiLoop**：循环载体 phi（跨迭代累加 acc/u0、条件更新 p0/p1/s0/acc2）+ 循环内分支 phi 混合，trip count 随 branch（3–5），循环体内穿插 gcHelper；部分 branch 组合全程不触发某分支 → 该局部必须保持零值/nil；
- **phiNested**：分支内先赋值再调用 gcHelper（phi 值在调用点存活）、if 内嵌 if/else（r%2 子条件）、switch（r%3 子条件），join 后 gcHelper + 按 (branch, r%2, r%3) 独立期望校验。

期望全部由 (r, seed, branch) 独立重算（校验函数不读被探局部），任何错值/非零未赋值局部/GC 后变化即 FAIL。

## 来源

- `docs/research/search_llvm_uaf.md` C2 行（[#191909](https://github.com/llvm/llvm-project/pull/191909) / [9073b4d71](https://github.com/llvm/llvm-project/commit/9073b4d71)）与来源索引（PromoteMemToReg×lifetime 族）；
- `docs/research/search_based_batch.md` b05 行；
- 手法复用 `stress/v05_condinit_aggregate_locals`（条件初始化 + dirtyAll 脏栈 + join GC + 零值/canary 双判据）；机制面差异见上。

## 不变量

1. 固定轮数 ≥3 时每 worker：3 变体、3 分支、r%2、r%3 子路径全覆盖（`seenVariant==0b111` 等）；
2. phiIfElse：12 个局部按 (branch) 独立期望精确匹配；未走分支局部必须零值/nil；
3. phiLoop：acc/acc2/u0/p0/p1/s0/x0 == 循环算术独立重算值；未触发分支的局部保持零值/nil；
4. phiNested：按 (branch, r%2, r%3) 独立期望精确匹配（嵌套路径各走各的期望）；
5. join GC 后值不变（gcHelper 是 noinline safepoint，校验即"GC 后校验"）；
6. phi 帧内 GC 后 young 池节点完好（根 = phi 帧局部/本帧 slice）；
7. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished == workers`；收尾 quiesce 后 goroutine 回基线（+4 容差）；
8. 末行 `STRESS PASS b05_llvm_mem2reg_phi`——官方 Go 恒 PASS；**崩溃/错值 = 编译器 bug**。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤16） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | 变体/分支/ID 种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 32 | `seconds=0` 时每 worker 轮数（≥3 时断言全覆盖） |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

## 失败判读

- `phi 错值/初值未定义`（局部 got≠want）：mem2reg 提升后 phi 拿到错误初值/残留值；
- `phi 错值/陈旧指针`（p0–p3 指针失配）：被提升指针局部错值（或读到脏槽残留）；
- `未走分支局部非零`：未赋值分支的局部被错误初值污染；
- 进程崩溃（`found bad pointer` / `invalid pointer found on stack` / `pointer to free object`）：被删除 store 使栈槽残留陈旧指针，GC 扫到即命中；
- `coverage=...`：固定轮数下变体/分支/嵌套路径未全覆盖（场景退化）；
- `no worker progress`：watchdog 超时（附全栈）；
- `goroutines baseline ... leak`：收尾 goroutine 泄漏；
- `-race` 下失败：数据竞争（设计无共享可写状态，正常应无报告）。

## 运行

```bash
SUITE=stress FILTER=b05 STRESS_SECONDS=3 PROFILES=soak,window REPEAT=1 TIMEOUT=180 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
SUITE=stress FILTER=b05 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=8 PROFILES=base,clobberfree REPEAT=1 TIMEOUT=300 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
SUITE=stress FILTER=b05 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 BUILD_FLAGS=-race PROFILES=base REPEAT=1 TIMEOUT=400 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
```
