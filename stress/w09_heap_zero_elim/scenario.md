---
id: w09_heap_zero_elim
priority: P0
covers: [L05, L18, L17]
requires: []
default_seconds: 60
max_workers: 32
---

# 场景

堆对象零初始化消除的定向压力，直指 gollvm 的 **GoHeapObjAccess（零初始化消除）、GoCallocize（calloc 化）、GoReplaceZeroAllocs**。每个 worker 每轮按 seed/轮次轮换顺序完整执行 5 种形态：

| 形态 | 代码骨架 | 直指的窗口 |
|---|---|---|
| A 条件部分初始化 | `b := newBig()`（26 个指针字段、400B，5 组）→ 按 seed 只写 1–4 组字段（另有 `b.m0=nil`/`b.t0=""`/`b.b0=nil` 显式零写）→ **立即 `runtime.GC()`** → 未写组必须严格为零、已写组 canary 正确 → 补齐其余组 → GC → 全量校验 | 部分字段覆盖后 GC 扫描未写槽；GoReplaceZeroAllocs |
| B 大 makeslice 立即 GC | `s := make([]*node, N)`（N=4096..65536）**不写任何元素**→ 立即 GC → 全量校验 nil → 填充 → GC 抽样校验 | calloc 化后必须携带零内存 |
| C 大结构体数组 | `arr := make([]Kv, N)`（`Kv` 含 string/*node/[]byte/any，N=4096..16384）→ 立即 GC 全量校验零值 → 填充 → GC 校验 → `arr=arr[:n/2]` → GC → 恢复长度校验尾部 → 删除窗口 `arr[i]=Kv{}` → GC 校验零 → 重填 → GC 校验 | 大对象/结构体数组的分配零化与槽位覆盖 |
| D zero-size/zerobase | `new(struct{})`、`make([]struct{}, N)`、`make([]*node, 0, 16)` 的 **cap 区域**（`s[:cap(s)]`）→ 立即 GC → cap 区 16 槽必须全 nil → append 填满并校验 → 截断后重 append 覆盖槽位 | zerobase/零尺寸分配与 cap 区扫描 |
| E 条件互斥分支 | seed 决定走两支之一：分支 0 初始化组 {p, slice/map}，分支 1 初始化组 {string/bytes, interface/func, int64/array}；GC 后另一支字段组必须保持零 → 补齐 → GC 全量校验 | 条件分支跳过初始化后的字段零值 |

每轮至少包含 5 次“分配后立即 GC”的窗口（形态 A/B/C/D 各含一次以上显式 GC）；分配前先丢弃上一轮同类对象（`prevBig`/`prevSlab`），并定期先 GC 再分配，促使本轮 `make`/`new` 复用可能含旧指针的脏 span。独立 gcChurn goroutine 持续分配 + `runtime.GC()`；`GOMAXPROCS=1` 时 `Gosched + Sleep(1ms)` 让出。

## 机制空白

现有 s02 只做“分配后立即逐元素校验”，l18_heap_zero_churn 覆盖 FreeOSMemory + 大对象；没有场景专门构造：

- 新堆对象**只写部分字段组后立即 GC**，让 GC 扫描未写槽；
- 大 `make([]*node, N)` 在**没有任何写入**的情况下立即 GC；
- 大结构体数组（含 string/slice/interface）分配后立即 GC 与删除窗口重置；
- `make([]*node, 0, 16)` 的 **cap 区域**跨 GC 的零值；
- 条件互斥分支跳过初始化后的未写字段零值；
- 显式零写（GoReplaceZeroAllocs）与随后部分覆盖的交互。

## 不变量

1. 形态 A：立即 GC 后，未写组所有字段严格为零（指针 nil、slice/map nil、string 空、`any`/func nil、`pad` 全 0）；已写组 canary 正确；补齐后再 GC 全量正确；
2. 形态 B：`make([]*node, n)` 写入前经一次 GC 后，**全部 n 个元素**均为 nil；填充后抽样与端点 canary 正确；
3. 形态 C：新 `make([]Kv, n)` 经 GC 后全部元素严格零值；填充后正确；截断到 n/2 再 GC、恢复长度后尾部元素仍正确；删除窗口显式置 `Kv{}` 后 GC 窗口全零、窗口外不变；重填后窗口 canary 正确；
4. 形态 D：`new(struct{})` 非 nil 且可解引用；`make([]struct{}, N)` 长度正确且可 append；`make([]*node, 0, 16)` 的 cap 区经 GC 后 16 槽全 nil，append 后 canary 正确，截断重 append 的槽位被覆盖；
5. 形态 E：未走分支的字段组在 GC 后严格为零，已走分支 canary 正确；补齐后全量正确；
6. 每轮 5 种形态全部执行；固定模式每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；
7. 每 worker `checks>0`、`started==finished`；收尾 quiesce 后 goroutine 回基线（+4 容差）；
8. 末行 `STRESS PASS w09_heap_zero_elim`。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤32） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL 并附全栈 |
| `UAF_SEED` | 1 | seed；决定字段组部分初始化 mask、数组长度/窗口位置、canary |
| `STRESS_FIXED_ROUNDS` | 8 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

内部常量：`Big` 26 个指针字段 / `unsafe.Sizeof` 400B（preflight 断言 ≥384）；`N_slab=4096..65536`；`N_kv=4096..16384`。仅标准库。

## 失败判读

- `group0 pN not zero after immediate GC` / `group1 ... not nil` / `group2 ... not empty` / `group3 ... not nil` / `group4 ... not nil`：分配零化被消除或 calloc 化未清零——GC 扫描到未写槽；clobberfree/脏 span 复用时最敏感；
- `make([]*node,N)[i] non-nil after immediate GC`：大 makeslice 零内存不成立（GoCallocize/GoHeapObjAccess 错误）；
- `kv[i] not zero after immediate GC`：大结构体数组分配零化错误；
- `Big.pad[...] not zero`：非指针字段的零初始化也被错误消除；
- `... lost/corrupted`：已写字段被 GC 错误处理（canary 被覆盖/对象提前回收）；
- `cap[i] non-nil after immediate GC`：`make([]*node,0,16)` 的 cap 区域未零化；
- 进程崩溃且 stderr 含 `invalid pointer found on stack` / `found pointer to free object` / `SIGSEGV`：未初始化槽中的垃圾指针被 GC 扫描；
- `rounds=... want=...` / `started/finished` 不等 / `no rounds/checks`：worker 提前退出；
- `goroutine baseline ... leak`：收尾泄漏；
- `无 worker 进展`：卡死/GC 饥饿，附全栈。

## 运行

```bash
SUITE=stress FILTER=w09 STRESS_SECONDS=3 PROFILES=soak,window REPEAT=1 TIMEOUT=180 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
SUITE=stress FILTER=w09 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=10 PROFILES=base,clobberfree REPEAT=1 TIMEOUT=300 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
SUITE=stress FILTER=w09 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 BUILD_FLAGS=-race PROFILES=base REPEAT=1 TIMEOUT=400 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
```

## 来源

- `docs/research/stress_batch7_design.md` w09 条目；
- gollvm pass：`GoHeapObjAccess`（零初始化消除）、`GoCallocize`（calloc 化）、`GoReplaceZeroAllocs`；
- `go/src/runtime/malloc.go`（mallocgc 零化/大对象 span 复用）、`go/src/runtime/mgcmark.go`（堆对象扫描）；
- 相邻场景：s02（fresh slab 逐元素零校验）、l18_heap_zero_churn（FreeOSMemory/大对象）、w03（大 map value）——均无“部分初始化后立即 GC”形态。
