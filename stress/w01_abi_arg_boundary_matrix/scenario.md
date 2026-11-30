---
id: w01_abi_arg_boundary_matrix
priority: P0
covers: [L17, L11]
requires: []
default_seconds: 60
max_workers: 32
---

# 场景

参数寄存器溢出**精确边界**矩阵。按 `GOARCH` 取本项目 ABI 的整数参数寄存器数（amd64 = 6：`AX,BX,CX,DI,SI,R8`；arm64 = 8；其余架构保守取 8），为 3、4、5、6、7、8、9、10 个 `*node` 参数**各声明一个独立 `//go:noinline` 函数**，恰好覆盖“寄存器已满 / 刚溢出到栈”的两侧（amd64：6→7；arm64：8→9）。每个函数体内**先 `runtime.GC()`**，再逐个校验参数的 canary（`v == nodeMagic(id)`）并求和。

同时覆盖 ABI 的聚合拆分与返回形态：

- `struct{a,b *node; x,y int64}`：指针与标量混合字段，按寄存器/栈拆分传递；
- `struct{p [3]*node; s string}`：string 占 2 word；
- 232B `Big`（12 指针 + words + pad）：`>128B` byval 走栈；
- 返回 `(int64, *node, [2]*node, int64)`：寄存器 + 聚合混合；
- 返回 `(Big, int64)`：goret（隐藏结果指针）+ 寄存器；
- 值 receiver 为大 struct 的方法 `func (b Big) ReceiverSum(k int64) int64`：receiver 占参数寄存器/栈。

每轮为 worker 分配 16 个同批 node（canary 由 id 决定），按 **seed 派生的随机顺序**调用矩阵全部 14 个形态；每个形态的返回值（checksum）与纯 Go 期望逐一比对。所有被调函数/方法在 GC 后校验指针参数、聚合字段、receiver 字段仍指向正确对象。独立 GC churn goroutine 并发施压；window（GOMAXPROCS=1 + STW + checkmark）必跑。

来源：`go/src/cmd/compile/abi-internal.md`（寄存器参数 ABI、溢出与聚合拆分）、issue1（arm64-only 计数差异）、z01–z09 无命中后对“精确边界值”空白的补点。

## 机制空白

现有 u/x 系列最多 8 个参数，但从未按架构的寄存器边界**精确布点**；w01 在 amd64/arm64 上分别覆盖 5/6/7 与 7/8/9 两侧，并同时压混合指针+标量聚合的寄存器拆分、byval>128B 的栈传递、goret+寄存器混合返回和值 receiver 的大 struct 传递。

## 不变量

1. 每个 `fN`（N=3..10）/聚合/byval/返回/方法形态的 checksum 与该形态的纯 Go 期望完全一致；
2. 每个被调函数内部 `runtime.GC()` 之后，全部 `*node` 参数/字段仍指向原对象且 `v == nodeMagic(id)`、`tag == "w01"`（canary 失配 = 指针指向已回收/复用对象）；
3. 混合返回的 `*node`、`[2]*node` 身份与内容在返回后再次 `runtime.GC()` 仍正确；goret 返回的 `Big` 全部指针字段在 GC 后完好；
4. 值 receiver 方法内 GC 后 receiver 指针字段完好；调用方帧中的大 byval 局部在返回后 GC 仍完好；
5. 每轮恰好调用 `len(shapes)=14` 个形态，顺序由 `UAF_SEED` 与轮次派生；
6. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished`；
7. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
8. 最后一行 `STRESS PASS w01_abi_arg_boundary_matrix`。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤32） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | node id / 调用顺序种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 32 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

## 失败判读

- `canary mismatch: pointer to freed/reused object`：GC 后参数/字段指向错误对象——参数区/栈图/聚合拆分错误（重点看 `shape=`、`arg=`）；
- `returned pointer identities wrong` / `returned aggregate contents corrupted`：混合返回的寄存器/聚合槽没写回或写错；
- `Words[...]` / `Pad[...]` mismatch：byval 大 struct 拆分拷贝损坏；
- `nil node parameter`：参数寄存器/栈槽被清零或未传递；
- `no worker progress`：watchdog 超时（GC 或调用卡死），附全栈；
- `goroutines baseline ... leak`：收尾 goroutine 泄漏；
- 仅在 `window`/`soak` 下失败：栈复制/并发 GC 下的参数 liveness 问题；base 也失败多为 ABI 传递逻辑错误。

## 运行

```bash
SUITE=stress FILTER=w01 STRESS_SECONDS=3 PROFILES=soak,window REPEAT=1 ./run.sh
SUITE=stress FILTER=w01 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=10 PROFILES=base,clobberfree REPEAT=1 ./run.sh
SUITE=stress FILTER=w01 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 BUILD_FLAGS=-race PROFILES=base REPEAT=1 ./run.sh
```
