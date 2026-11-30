---
id: w06_byval_param_addr_escape
priority: P0
covers: [L17, L18]
requires: []
default_seconds: 60
max_workers: 32
---

# 场景

byval 参数**取址逃逸**。`//go:noinline func escapeParam(b Big) *Big { return &b }`：`Big` 488B（>128B，含 12 个 `*node`、8 个内联 `node`、words），返回参数地址时编译器**必须把参数副本堆化**。若错误地让返回值指向调用方参数区/旧栈帧，调用方返回 + GC + 脏栈复用后即 UAF。

覆盖变体（每轮每个变体 2 次）：

- a) `escapeParam`：返回 `&b`；
- b) `escapeField`：返回内部指针 `&b.p[3]`；
- c) `escapeSlice`：返回 `[]*node{&b.p[0], &b.p[7]}`（内部指针切片）；
- d) 值 receiver 方法 `func (b Big) Addr() *Big`；
- e) 泛型 `func addr[T any](v T) *T` 实例化 `Big`；
- f) 参数地址存入**全局数组** `gGlobal[idx] = &b`，调用方返回后 GC 再读；
- g) 参数地址送入 **chan** `ch <- &b`，调用方返回后 GC 再读。

探针：

- 逃逸出的 `*Big` 注册 finalizer——对象仍被强引用期间 finalizer 执行 = FAIL；
- `weak.Make` ——强引用期间 weak 指针被清空 = FAIL；
- 调用方在**返回后立刻 GC**，再经逃逸指针读全部字段（Ptrs 的 node id/v/tag、内联 `p[i]`、Words、Seq）；
- 脏栈铺垫（同 y01 手法）：`dirtyRec` 以深度 `6..37` 抖动把各层帧的指针槽刷满短命 node 并在底层 GC；返回后对象不可达，后续 GC 释放，栈槽留下陈旧指针字；`victimRec` 同签名同帧尺寸同深度下降，在最底层调用逃逸函数，使参数区落在脏栈上，让“错误指向旧参数区”更易显形。`victimRec` 的未初始化指针数组必须被入口 zero-point 清零（非 nil 立即 FAIL）。
- 跨轮次仍保住上一轮逃逸出的 `*Big`，下一轮 GC 后再次校验全部字段。

每轮 14 次逃逸 + 1 次探针；独立 GC churn 并行；window（GOMAXPROCS=1 + STW + checkmark）必跑。

来源：`go/src/cmd/compile/internal/escape`（参数堆化/leaking param）、`go/src/cmd/compile/abi-internal.md`（byval 参数布局）、`go/src/runtime/mfinal.go`（finalizer）与 `go/src/weak`（弱指针）、y01（脏栈手法）。

## 机制空白

现有场景未覆盖“按值大参数 **取址** 后返回/存储”的堆化路径；w06 覆盖普通返回、内部指针、内部指针切片、方法 receiver、泛型实例化、全局/chan 存储六类逃逸出口，并用 finalizer + weak + 脏栈 + 返回后立即 GC 四重探针确认逃逸对象已正确堆化且存活。

## 不变量

1. 所有逃逸出的 `*Big` 在调用方返回并 GC 后，`Seq`、12 个 `Ptrs`（id/v/tag）、8 个内联 `p[i]`、8 个 `Words` 全部等于传入值（任何失配 = 指向旧栈参数区/UAF）；
2. 内部指针 `&b.p[3]`、`[]*node{&b.p[0], &b.p[7]}` 在 GC 后仍指向正确的内联 node；
3. 全局数组/chan 保存的 `*Big` 在 GC 后仍可读且内容正确；
4. 强引用期间 finalizer 从不执行（`finalized == 0`）、`weak.Value()` 不清空；
5. `victimRec` 未初始化指针槽按 Go 语义为零值（非 nil = zero-point 缺失，立即 FAIL）；
6. 上一轮逃逸的 `*Big` 在下一轮 GC 后仍完好；
7. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮，每轮 `2*7=14` 次逃逸；`started == finished`；
8. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
9. 最后一行 `STRESS PASS w06_byval_param_addr_escape`。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤32） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | node id / 脏栈深度种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 32 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

## 失败判读

- `Seq=... want=...` / `Ptrs[...] id=... want=...` / `inline p[...]`：逃逸指针指向旧参数区或已回收对象（参数未堆化/UAF）；
- `inline &p[...]`：内部指针未随参数副本一起堆化；
- `reachable escaped *Big was finalized`：可达对象被提前终结——堆化对象生命周期错误；
- `weak pointer cleared while *Big strongly reachable`：对象被错误回收/弱指针语义错误；
- `uninitialized stack pointer slot not zeroed`：栈帧 zero-point 缺失（脏栈被 GC 误扫）；
- `escaped *Big is nil`：chan/全局存储路径丢失指针；
- `no worker progress`：watchdog 超时（GC 或逃逸调用卡死），附全栈；
- `goroutines baseline ... leak`：收尾 goroutine 泄漏；
- 仅在 `soak`/`window`/`clobberfree` 下失败：堆化/栈复用类 UAF（base 也失败多为逃逸逻辑错误）。

## 运行

```bash
SUITE=stress FILTER=w06 STRESS_SECONDS=3 PROFILES=soak,window REPEAT=1 ./run.sh
SUITE=stress FILTER=w06 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=10 PROFILES=base,clobberfree REPEAT=1 ./run.sh
SUITE=stress FILTER=w06 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 BUILD_FLAGS=-race PROFILES=base REPEAT=1 ./run.sh
```
