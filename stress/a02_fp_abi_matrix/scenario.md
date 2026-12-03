---
id: a02_fp_abi_matrix
priority: P0
covers: [L17, L11]
requires: []
default_seconds: 60
max_workers: 32
---

# 场景

浮点 ABI 矩阵（w01 只打整数参数，浮点参数/返回/寄存器保活全空白）。按项目 ABI 的 8 个浮点参数寄存器（amd64 XMM0–7 / arm64 V0–7）设计边界：float64 参数 1/2/3/4/8/16 个独立 noinline 函数（f8=刚满，f16=溢出 8 个栈传；stock amd64 实际有 15 个 fp 参数寄存器、f16 也全在寄存器——校验是位模式的、不依赖具体分配，边界两侧都被覆盖）。每个函数体内先 `runtime.GC()` 再逐参数 `math.Float64bits`/`math.Float32bits` **位模式精确校验**，并校验指针参数 canary；返回值在调用方经 `runtime.GC()` 后再逐位校验。

覆盖形态（20 个 shape，按 seed 乱序轮转）：

- `f1/f2/f3/f4/f8/f16`：float64 参数个数边界；
- `mixed`：8 浮点（XMM 打满）+ 6 整数（整数寄存器打满）+ 3 指针（指针溢出到栈传参区，走栈传参区栈图）；
- `interleave`：f/i/p 跨类交错——整数类 9 个值，最后 3 个整数溢出栈传参区（指针留寄存器），与 mixed 互补；
- `f32x4`/`f32mix`：float32 参数（4 连 + 与 int/指针混排）；
- `aggByval`/`aggRet`：struct{a,b float64; p *node} byval 进寄存器字段拆分 / 聚合返回字段拆进返回寄存器；
- `retF1/retF2/retF4/retMix`：float 返回值 1/2/4 个 + 混合返回 (float64,int64,*node,float64)；
- `spec16`/`specF32`：特殊位模式常量表（±0、最小次正规、±Inf、不同 payload 的 qNaN、2^53/2^53+1/2^63、0.1）经参数往返，位模式逐位保持；
- `conv`：float64↔int64、float64↔float32 转换边界（表驱动独立期望：截断向零、超范围饱和 INT64_MIN、舍入到最近偶）；
- `volatile`：callee 内无调用窗口累计的中间值跨 GC（GC 前后位模式自比对，有限值输入保证跨架构 IEEE 确定性）；
- 脏栈铺垫：每 shape 调用前按 seed 抖动深度递归（每帧 2 指针槽 + 1 浮点槽，unwind 校验），改帧布局。

来源：`audit_abi_arch.md` G2（浮点 ABI 矩阵：gollvm 对浮点参数的寄存器分配/溢出栈槽、GC 对浮点寄存器类的忽略路径、混合排布下指针被挤到栈传参区的栈图覆盖均无验证）；`go/src/runtime/abi_test.go`（fp 参数/返回位模式往返）、`go/src/cmd/compile/internal/abi`（寄存器分配规则）。

## 不变量

1. 每个 float 参数/返回值的位模式与期望逐位相等（`math.Float64bits`/`Float32bits`，NaN payload/±0/次正规全部精确）；
2. 每个 *node 参数/返回指针 canary 完好（`v == nodeMagic(id)` 且 `tag == "a02"`）；
3. callee 内 GC 前后的 volatile 中间值位模式一致；
4. 转换边界结果与表驱动期望一致（int64 截断/饱和、float32 舍入、f32→f64 精确加宽）；
5. 每个 shape 的 checksum == 纯 Go 期望；固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；
6. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
7. 最后一行 `STRESS PASS a02_fp_abi_matrix`；崩溃/位失配即命中。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤32） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | 位模式/变体顺序种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 32 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

## 失败判读

- `bits=... want=... (常量位模式丢失)`：特殊常量（NaN/±0/次正规）经参数/返回往返位模式改变——浮点寄存器/栈槽被破坏；
- `checksum=... want=...`：shape 返回值失配（参数被调包或返回值位级错误）；
- `node ... canary mismatch`：混排 shape 中指针参数被回收/复用（栈传参区栈图漏标）；
- `intermediate corrupted across GC`：GC 破坏了浮点寄存器/栈槽中的活值；
- `int64(...)=... want=...`：转换边界语义错误（截断/饱和/舍入）；
- `returned pointer identity lost`：混合返回指针被调包；
- `no worker progress`：watchdog 超时，附全栈；
- 只在 window（GOMAXPROCS=1+STW）下失败：GC 对浮点寄存器的保存/恢复路径；soak/base 也失败多为 ABI 参数传递错误。

## 运行命令

```bash
SUITE=stress FILTER=a02 STRESS_SECONDS=60 PROFILES=soak,window ./run.sh
SUITE=stress FILTER=a02 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=10 PROFILES=base,clobberfree ./run.sh
BUILD_FLAGS=-race SUITE=stress FILTER=a02 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 PROFILES=base ./run.sh
```
