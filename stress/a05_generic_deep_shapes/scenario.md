---
id: a05_generic_deep_shapes
priority: P0
covers: [L01, L17]
requires: [generics]
default_seconds: 60
max_workers: 16
---

# 场景

泛型深层形态矩阵（`docs/research/audit_frontend_types.md` §1 缺口：泛型方法独立类型参数/泛型闭包捕获字典/递归泛型/泛型 chan·map 字段/类型参数断言/联合近似约束全为 ✗ 或 ◐）。现有泛型场景几乎全是 `[T any]` 单参数值接收者（y03 最深点为 F-bounded 约束接口 + 字典/单态化双路径）；本场景打形状字典机制的最深形态，每形态每轮 `gcGate()` 边界注入（构造/调用前中后）+ 独立 GC churn 并发施压：

1. **泛型方法/函数独立类型参数 + 指针接收者**：`mapBox[T,U](*Box[T], func(T) U) *Box[U]` 双独立类型参数字典路径，实例化 (int,*node)/(*node,string)/(string,[]*node)/(rec,*node) 四对 + `chainBox[T,U,V]` 三类型参数链 + 指针接收者泛型方法 `(*Box[T]).Ref()`（新盒身份校验）。**注意：方法自身独立类型参数 `func (b *Box[T]) Map[U any]` 官方 Go 1.24.1 parser 直接拒绝**（`method must have no type parameters`，golang/go#49085 未实现——实测 go1.24.1 `go/parser` 2783 行硬性报错），故以自由函数等价形态覆盖同一字典路径；CoreGoLLVM 若支持该形态可升级本场景为方法形态；
2. **泛型闭包捕获字典**：`installClosure[T]` 泛型函数内创建闭包捕获 T 类型值（连同形状字典）并逃逸到全局槽（`gFns []func() int64` + 锁），T=*node/rec/string 三实例化；每轮安装 3 个 + 调用全部存量闭包（跨多轮 GC 校验捕获值）+ 裁剪最旧（闭包/字典成垃圾施压）；
3. **递归泛型类型**：`Tree[T]{v T; kids []*Tree[T]}`（T=*node/rec），深度 [4,10] 满二叉树构建 → GC → 全树遍历校验（节点数 == 公式 + 每节点 canary）→ 摘除根的一棵子树（成垃圾）→ GC → 存活部分再校验；
4. **泛型 struct 的 chan/map 字段**：`ChanBox[T]{ch chan T; m map[string]T}`（T=*node/string）跨 GC put/get/take/delete，校验 chan FIFO 顺序 + map 键存在性 + canary；
5. **类型参数断言**：`asPtr[T](x any) *T`（`x.(*T)`，含 T=*node 两层指针失败路径）+ `asVal[T](x any) (T, bool)`（`x.(T)`）ok/失败路径 + 指针身份校验 + 断言结果跨 GC；
6. **联合近似约束**：`sumBytes[T ~[]byte|~string]`，实例化 []byte/myBytes(~[]byte)/myString(~string)/string 四实例化 + 256B 大输入 + 二次调用（实例化字典复用）；
7. **泛型排序/二分**：`slices.SortFunc`（比较器内每 256 次比较 `gcGate()`——排序中途元素只由 sort 帧持有）+ 有序性校验 + `slices.BinarySearchFunc` 逐元素身份校验 + 排序后跨 GC 抽样 canary。

另每轮一次 `weak.Make` 强引用探针（gate 后 `Value()!=nil` 且强引用仍持有）。

## 来源

- `docs/research/audit_based_batch.md` a05 行（frontend #1：泛型方法(独立类型参数)/泛型闭包/递归泛型/泛型 chan·map 字段/`v.(T)` 断言/`~[]byte|~string` 联合约束）；
- `docs/research/audit_frontend_types.md` §1 泛型表（泛型方法独立类型参数 ✗、泛型闭包 ✗、递归泛型 ✗、泛型 chan/map ◐、类型参数断言 ◐、联合约束 ✗）、§三 G1 候选清单；
- 手法复用 `stress/y03_generic_ret_slot`（fillable/check 形态、三路调用、weak 探针、脏帧下降骨架）、`stress/x13_safepoint_matrix`（每步 noinline 边界注入 GC）。

## 不变量

1. 每轮 mapBox 4 对 (T,U) + chainBox 三参数链 + Ref 方法 = 6 次实例化；每实例化结果跨 GC canary/身份校验；
2. 每轮闭包安装 3 个（T=*node/rec/string），全部存量闭包每轮被调用并逐次校验捕获值；全局闭包池 ≤ `closureWindow`(96)；
3. 树：构建后节点数 == `(fan^(depth+1)-1)/(fan-1)`；摘除后 == `1+(fan-1)·size(depth-1)`；每节点 canary 与 (seed,base) 公式一致；
4. chan/map：FIFO 顺序 + map 键存在性 + 值 canary；已删除键必须缺席；
5. 断言：成功路径指针身份一致，失败路径 nil/false；每轮 8 次断言（4 ok + 4 fail，会计校验）；
6. 联合约束：sum 与逐字节累加公式一致（四实例化）；
7. 排序：结果严格非降序；BinarySearchFunc 对每元素命中且身份一致；
8. 每轮 weak 探针 + 心跳持续增长（watchdog 6 周期无进展 → FAIL 附全栈）；
9. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`started == finished == workers`；
10. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
11. 最后一行 `STRESS PASS a05_generic_deep_shapes`——官方 Go 恒 PASS；**崩溃 = 编译器 bug**（字典/形状实例化栈图漏标），PASS = 本轮未触发。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤16） |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | 确定性 ID/种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 30 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径（fatal error 现场） |

## 失败判读

- 进程崩溃（`found bad pointer in Go heap` / `pointer ... to unallocated span` / `marked free object`）：**字典/形状实例化栈图漏标**，某 gate GC 扫到脏槽——直接 FAIL；
- `canary mismatch` / `nil *node` / `nil *Tree` / `string 损坏`：泛型值拷贝损坏或对象被提前回收——**确定性 UAF**；
- `身份漂移` / `BinarySearchFunc 身份/结果错`：实例化后类型/字典错乱；
- `结果仍被强引用却已回收`（weak）：栈图漏标最直接判据；
- `map 实例化=... want=...` / `断言次数=...` 等：会计损坏；
- `no worker progress`：watchdog 超时（GC 卡死），附全栈；
- `goroutines baseline ... leak`：收尾 goroutine 泄漏；
- 只在 `window` 失败：漏标/并发窗口；`detector` 崩溃：释放对象被再次访问（UAF）。

## 运行

```bash
SUITE=stress FILTER=a05 STRESS_SECONDS=60 PROFILES=soak,window ./run.sh
SUITE=stress FILTER=a05 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=8 PROFILES=base,clobberfree ./run.sh
BUILD_FLAGS=-race SUITE=stress FILTER=a05 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 PROFILES=base ./run.sh
```

## 已知限制

- `func (b *Box[T]) Map[U any]`（方法自身独立类型参数）在官方 Go 1.24.1 不可编译（golang/go#49085 未实现，parser 报 `method must have no type parameters`），场景用等价自由函数 `mapBox[T,U]` + 指针接收者泛型方法 `Ref` 覆盖；CoreGoLLVM 支持该形态后应升级为方法形态。
- `requires: [generics]`：无泛型能力的工具链用 `CAPS=generics` 过滤。
