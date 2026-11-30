---
id: w10_wb_addr_obfuscation
priority: P0
covers: [L18, L07, L17]
requires: []
default_seconds: 60
max_workers: 32
---

# 场景

写屏障 + **GoRemoveStackWriteBarriers 地址判定**的定向压力。每个 worker 先构造并按两轮 `runtime.GC()` 晋升老年代：

- `oldBig`：`f[1024]` 个 `obField`，每元素 4 个指针字段（`*node` / `[]*node` / `map[int64]*node` / `any`），合计 **4096 个指针字段**，`unsafe.Sizeof` ≈ 57KB；
- `[]*node` slab：10000 项。

每轮分配一条年轻链（8 节点，id/v/tag/pay 均按 seed 派生），随后经 8 条**地址混淆路径**把链头写进老对象/老 slab。每条路径写入后立即 `runtime.GC()`，再经**合法类型引用**读回 young 链并逐节点校验 id/v/tag/pay：

| 路径 | 写入形态 | 混淆点 |
|---|---|---|
| a | `pp := (**node)(unsafe.Pointer(uintptr(unsafe.Pointer(&old.f[idx].p)) + addrZero)); *pp = young` | uintptr 绕一圈同址；`addrZero` 是运行时可变的 0，阻止编译器折成直接指针 |
| b | `raw := (*[8]byte)(unsafe.Pointer(&old.f[idx].p)); *(* *node)(unsafe.Pointer(&raw[0])) = young` | `*[8]byte` 视图 + 偏移后回转 |
| c | `base := unsafe.Pointer(&old.inner); *(* *node)(unsafe.Add(base, unsafe.Offsetof(inner.e))) = young` | 嵌套 struct 基址 + 字段偏移指针算术（a/e/f/h 轮换） |
| d | `var i any = old; i.(*oldBig).f[idx].p = young` | interface 拆装后的写 |
| e | `sl := unsafe.Slice((*unsafe.Pointer)(unsafe.Pointer(&old.f[idx].p)), 1); sl[0] = unsafe.Pointer(young)` | slice 别名（`[]unsafe.Pointer` 视图） |
| f | 同 e，目标为 `w.slab[idx]` | 老 `[]*node` 元素别名 |
| g | `lb := old; lb.f[idx].i = young; lb.f[idx].s = []*node{young, young.next}; lb.inner.g = young` | 堆上 big 经**局部指针别名**访问（应保留屏障） |
| h | `var sb stackBig; storeStack(&sb, young)`（noinline） | **栈上局部 big** 的字段直写（地址判定应允许删除屏障），覆盖 *node/[]*node/map/any/嵌套 struct |

每种路径的 young **只经目标字段可达**：写入函数内分配、返回后局部引用消失；GC 后先分配 64 个新 young 垃圾（促使被误回收的槽位复用/覆写），再读回目标校验。若地址判定把堆地址误判为栈而删除屏障、或写屏障漏发，young 会被错误回收/覆写，读回即 canary 不符或进程崩溃。

每轮开始/结束还全量校验 `oldBig` 的 4096 个字段（`p/s/m/i` 内容）与 slab 抽样，并在轮末把被改写槽位恢复为老对象。独立 gcChurn goroutine 持续分配 + `runtime.GC()`；`GOMAXPROCS=1` 时 `Gosched + Sleep(1ms)` 让出。

## 机制空白

现有 n04 只做普通字段/interface/map 的 old→young 写，y07 覆盖 typedmemmove + 栈 dst，z04 覆盖守卫内指针算术；没有场景专门构造：

- old→young 写入的地址经 **uintptr 往返 / *byte 视图 / 嵌套字段指针算术 / interface 拆装 / slice 别名** 混淆；
- 每条混淆写入后立即 GC 并经合法引用回读；
- 老 `[]*node` slab 元素经 `[]unsafe.Pointer` 别名写入；
- 堆 big 经局部指针别名 vs 栈上局部 big 直写的对照（前者必须保留屏障，后者允许删除屏障）；
- `-race` 下 uintptr 往返的 checkptr 形态（`//go:nocheckptr`，参考 z04）。

## 不变量

1. 每条路径写入并 GC 后，经合法类型引用读回的 young 链 8 节点 `id==base+i`、`v==(base+i)*7+3`、`tag==0x7710`、`pay` 正确，链长恰好 8；此前已写路径全部仍然正确；
2. 路径 g：`f[idx].i`（interface）、`f[idx].s`（含 young 链前两节点）与 `inner.g` 三者都指向本轮 young 链；路径 h：栈 `stackBig` 的 `p/s/m/i/nested.p/nested.q` 全部正确；
3. 路径 f：`slab[idx]` 指向本轮 young 链；
4. 每个老对象字段 `f[i].p`、`f[i].s`（2 项）、`f[i].m`（2 项）、`f[i].i` 的内容在轮开始/结束与 `inner.*` 均保持老节点 canary；slab 抽样/尾项正确；
5. 每轮 8 条路径全部执行；固定模式每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；
6. 每 worker `checks>0`、`started==finished`；收尾 quiesce 后 goroutine 回基线（+4 容差）；
7. 末行 `STRESS PASS w10_wb_addr_obfuscation`。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤32） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL 并附全栈 |
| `UAF_SEED` | 1 | seed；决定路径目标槽位、`inner` 字段轮换、canary |
| `STRESS_FIXED_ROUNDS` | 12 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

内部常量：`old_fields=4096`、`old_size` ≈ 57KB、`slab=10000`、`chain=8`、`paths=8`。preflight 断言 `unsafe.Sizeof(uintptr(0))==8`（`*[8]byte` 视图要求 64 位）。

## 失败判读

- `path=... young chain nil/corrupted`：old→young 边未被写屏障记录，young 对象被提前回收/覆写——尤其看 `window`（STW+`gccheckmark`）与 clobberfree；
- 仅某一路径失败：该地址混淆形态（uintptr/byte 视图/嵌套算术/interface/slice 别名）的栈地址判定错误，屏障被误删；
- `path=h-stack-write ...`：栈上 big 写入后 GC 丢 young——栈槽扫描/栈映射错误（允许删除屏障的形态本身不许丢内容）；
- 进程崩溃且 stderr 含 `found pointer to free object` / `invalid pointer found on stack` / `SIGSEGV`：读回已回收 young 或 GC 扫到坏指针；
- `old.f[...] corrupted` / `slab[...] corrupted`：老对象内容被混淆写入越界破坏；
- 仅 `-race` 失败：checkptr 报告 uintptr 往返/别名越界（除 `//go:nocheckptr` 的路径 a 外均为源码问题）；
- `rounds=... want=...` / `started/finished` 不等 / `no rounds/checks`：worker 提前退出；
- `goroutine baseline ... leak`：收尾泄漏；
- `无 worker 进展`：卡死/GC 饥饿，附全栈。

## 运行

```bash
SUITE=stress FILTER=w10 STRESS_SECONDS=3 PROFILES=soak,window REPEAT=1 TIMEOUT=180 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
SUITE=stress FILTER=w10 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=10 PROFILES=base,clobberfree REPEAT=1 TIMEOUT=300 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
SUITE=stress FILTER=w10 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 BUILD_FLAGS=-race PROFILES=base REPEAT=1 TIMEOUT=400 GOTOOLCHAIN=go1.24.1 TOOLCHAIN=stock ./run.sh
```

## 来源

- `docs/research/stress_batch7_design.md` w10 条目；
- gollvm pass：`GoRemoveStackWriteBarriers`（地址判定：栈地址可删屏障）、`GoWriteBarrier`（barrier 发射）、`gp/GoRemoveStackWriteBarriers.cpp:50-110`、`gp/GoWriteBarrier.cpp:39-83`；
- `go/src/runtime/mbarrier.go`（hybrid write barrier）、`go/src/runtime/mgcmark.go`；
- 相邻场景：n04（普通 old→young 图）、y07（typedmemmove+栈 dst）、z04（守卫内指针算术/`//go:nocheckptr`）、x12（survey 中的 typedmemmove×WB 缺口）——均无地址混淆链形态。
