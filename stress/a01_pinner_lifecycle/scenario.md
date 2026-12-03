---
id: a01_pinner_lifecycle
priority: P0
covers: [L18, L07]
requires: []
default_seconds: 60
max_workers: 32
---

# 场景

`runtime.Pinner` 生命周期全覆盖（此前全 stress 层零覆盖）：每轮构造含指针字段的大对象（`Big`，p + 8 指针槽 + 8 标量槽），`Pin` 后把 `unsafe.Pointer` 存入 C 风格容器（`[]unsafe.Pointer` 模拟 C 持有原始指针），多轮 `runtime.GC()` 期间对象必须**不移动、不回收、内容恒定**（经 `unsafe.Pointer` 重建对象读 canary）；随后 `Unpin` 并释放容器引用，再 GC，**finalizer 必须在轮询上限内执行**（Unpin 后对象可回收），`weak.Make` 交叉验证存活/回收，finalizer 内再校验对象自身标量完好。

变体矩阵（每 worker 按 seed 顺序轮转 9 个变体）：

- `whole`：Pin 整个对象；`interior`：Pin 对象内部字段（interior 钉住整个对象）；
- `arrayElem`：Pin 大数组（`[256]*node`，2KB）元素；`sliceElem`：Pin 切片元素（钉住背衬数组）；
- `ifaceBox`：Pin 接口装箱值（取 iface 2 字的数据字）；
- `multiPinner`：两个 Pinner 钉同一对象，单个 `Unpin` 后仍存活，全解 + 释放后才回收；
- `stackHeapRef`：Pin 期间对象同时被栈/堆引用，Pin 解绑后普通引用仍保活，全释放后回收；
- `uintptrHold`：容器换 `uintptr`（GC 不可见），pin 是唯一保活者——最接近真实 C 持有形态（读取走 `//go:nocheckptr` 助手，仅在 Pin 期间合法）；
- `nonHeap`：Pin 栈地址/全局地址/func 值/nil（runtime 允许的 no-op 路径，不得 panic，也不得影响其他对象正常回收，用哨兵对象验证）；
- **Unpin 时机矩阵**：`timing=0` GC 后 Unpin；`timing=1` GC 前 Unpin（对象立即可回收）+ 同一 Pinner 复用再 Pin 第二个对象。

来源：`audit_runtime_core.md` C-1 #2（Pinner 缺口：pin 列表若被 GC 标记忽略，对象被回收后 Go 侧指针静默悬挂，编译期/race 均查不出）；`go/src/runtime/pinner.go`（Pin/Unpin/pinnerCache 语义）、`go/src/runtime/pinner_test.go`（钉住跨 GC 断言）、`weak` 包语义（x14 同族探针）。

## 不变量

1. Pin 期间：对象地址恒定（容器记录的地址 == GC 后重建地址）、全部 canary 字段（Big 自身 + 其指针指向的 node）内容正确、`weak.Value() != nil`、finalizer 计数不增；
2. `multiPinner`：单个 Unpin 后以上全部继续成立；
3. Unpin + 释放容器引用 + GC 后：finalizer 在轮询上限内执行，`weak.Value() == nil`；
4. finalizer 回调内对象自身标量字段完好（回收对象内容未被破坏）；
5. `nonHeap` 变体：no-op Pin 不 panic，哨兵对象照常被终结（非堆 pin 不阻塞回收）；
6. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished`；
7. 收尾 quiesce 后 goroutine 回基线（+8 容差）；
8. 最后一行 `STRESS PASS a01_pinner_lifecycle`。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤32） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | canary/变体顺序种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 32 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

## 失败判读

- `pinned object MOVED addr=... want=...`：Pin 期间地址改变（Pin 未被运行时执行）；
- `node corrupted ... (pin 被忽略→对象被回收/复用)`：Pin 期间经容器读 canary 失配——pin 列表被 GC 忽略，确定性 UAF；
- `finalizer ran while pinned`：可达性/finalizer 语义错误（钉住的对象被终结）；
- `finalizer did not run within poll limit`：Unpin 后对象不可回收（pin 状态泄漏）；
- `weak lost while pinned` / `weak pointer still alive after unpin+release`：weak 交叉验证失败（保活方向与回收方向各一）；
- `weak lost after single Unpin` / `finalizer ran after single Unpin`：多 Pinner 引用计数错误；
- `no worker progress`：watchdog 超时（Pinner/GC 卡死），附全栈；
- `goroutine baseline exceeded`：收尾 goroutine 泄漏；
- 只在 clobberfree/soak 下失败：UAF/回收语义；base 也失败多为场景逻辑错误。

## 运行命令

```bash
SUITE=stress FILTER=a01 STRESS_SECONDS=60 PROFILES=soak,soak-single ./run.sh
SUITE=stress FILTER=a01 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=10 PROFILES=base,clobberfree ./run.sh
BUILD_FLAGS=-race SUITE=stress FILTER=a01 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 PROFILES=base ./run.sh
```

注：`uintptrHold`/`sliceElem` 的 `uintptr→pointer` 读取使用 `//go:nocheckptr`（该读取仅在对象被 Pin 期间发生，是合法的；checkptr 无法识别 Pin 语义，会误报）。
