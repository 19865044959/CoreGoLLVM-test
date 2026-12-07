---
id: c01_llvm_ptr_equality
priority: P0
covers: [L17, L11]
requires: []
default_seconds: 60
max_workers: 32
---

# 场景

LLVM 层 StackColoring 槽合并 × 指针相等一致性（#45725/#57725）：两个同帧并存（生命周期重叠）的栈对象地址必不等——编译器必须给不同槽；若 gollvm（LLVM 15.x）的 lifetime 标记/栈槽复用把它们错并（rust#107975 用 LLVM 15.0.7 复现该族），则地址相等断言 FAIL 或内容被覆写。官方 Go 为合法程序，必须全绿。

形态（每 worker 独立 seed，每轮覆盖）：

- **sameFrame**：同函数同时存活两个 `[32]*node` 数组 a/b，各自取址经 uintptr 比较——**同时存活必须不等**（官方 Go 语义保证）；各自 canary 全量校验；
- **escapePair**（#132085 同面）：连续两个 `[64]*node` 局部各经 noinline `recordAddr`（内部 GC）记录地址——同帧并存地址必不等；每段 canary 校验；keep 根锚（真实指针）入跨轮环；
- **recTree**（#57725 形态）：递归 + 条件分支声明同尺寸局部 + 分支内双局部地址不等断言 + 本帧 keep 根跨递归与 GC 后校验。

**判据安全性**：地址断言只在"两个对象同时存活"时做（此时官方 Go 必给不同槽）；跨轮校验一律经 keep 根锚（真实指针，GC 保活）；uintptr 只做同帧数值比较，**不做**"GC 后经 uintptr 解引用"（规范 UB：uintptr 不参与 copystack 重定位、死槽可合法复用——b02 原版教训）。

## 来源 issue

- [LLVM#45725 = bz46380 icmp×lifetime 语义](https://github.com/llvm/llvm-project/issues/45725) / [rust#107975 相等指针比较不相等（LLVM 15.0.7）](https://github.com/rust-lang/rust/issues/107975)
- [LLVM#57725 incorrect stack slot merging](https://github.com/llvm/llvm-project/issues/57725)
- [LLVM#132085 lifetime-start-on-first-use 错并](https://github.com/llvm/llvm-project/issues/132085)
- 调研：`docs/research/search_llvm_uaf.md` A2/A3/A4、`docs/research/stress_batch9_design.md` c01

## 不变量

1. sameFrame：同时存活数组地址必不等；各自 canary 正确；
2. escapePair：同帧并存地址必不等；两段各自 canary 正确；
3. recTree：分支双局部地址必不等；递归返回后本帧 keep 根 canary 正确；
4. 跨轮 keep 根锚环全量校验内容不变（对象未被提前回收）；
5. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished`；总轮数 > 0；
6. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
7. 末行 `STRESS PASS c01_llvm_ptr_equality`。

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

- `同帧并存地址相等（槽错并，#45725/#57725）`：StackColoring 把同时存活对象错并 → 地址相等断言 FAIL；
- `canary 失配（a/b 被覆盖）`：槽合并后一方内容被另一方覆写 → 内容断言 FAIL；
- `keep 根锚失配/为 nil`：跨轮保活失败（栈扫描/映射缺陷）。
