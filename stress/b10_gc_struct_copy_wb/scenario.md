---
id: b10_gc_struct_copy_wb
priority: P0
covers: [L18, L17]
requires: [reflect]
default_seconds: 60
max_workers: 32
---

# 场景

整 struct 拷贝漏写屏障（search_based_batch #b10，go#71228，1.22/1.23 backport 71229/71230）：`_ = *dst`（提前 nil check）后 `*dst = *sp` 的整结构拷贝（栈→堆）编译器漏插 `dst.ptr` 槽的写屏障 → 老对象持年轻指针无屏障 → 年轻对象被回收（zombie report `found pointer to free object`，GOMAXPROCS=2 约 5% 复现率）。

复刻要点：`f(dst *S, ptr *T)` 内 `_ = *dst` 提前 nil check + 局部 `s S; sp := &s; sp.ptr = ptr; *dst = *sp` 整拷 + 简单写屏障路径同框（原 repro 的 `g = nil`，本场景原子化保证 `-race` 干净）+ `allocbuf` 轮转（源指针清槽、新 T 补位——被拷贝的年轻 T 此后只经 dst 可达）+ 每拷前后 GC + GOMAXPROCS=2（soak profile）。

四变体：

- **a)** dst 为已晋升老对象（build 期两轮 GC 晋升）、src 为年轻对象——漏屏障 → 老对象扫不到年轻对象 → 被回收 → canary/身份失配或 zombie 崩溃；
- **b)** 拷贝在 noinline 函数内（`copyIntoDst` → `copySmall` 双层 noinline），GC 在调用前后；src（栈）随帧返回而死，GC 时年轻 T 唯一引用是 dst.ptr；
- **c)** src/dst 是 `[]bigS` 元素（13 字段多指针大 struct）——元素级整拷 `slab[di] = slab[si]`（typedmemmove 面；区别于 y07 的 copy/append 内建）；拷后 `clobberElem` 清掉源元素全部指针字段，年轻 T 只经 di 元素可达；拷贝即时性用 `reflect.DeepEqual` 双检；
- **d)** 拷贝后把 dst（smallS 与 bigS 元素）挂到全局槽再 GC。

校验：`T` 为 512B canary 对象（id/v/内部 blob 指针），`smallS`（3 指针槽）走编译期逐字段拷贝路径（71228 的漏屏障面），`bigS`（10+ 指针槽）走 typedmemmove 面；期望值只记 id 不记指针（校验路径不得保活年轻对象）；晋升锚（可达老 smallS）注册 finalizer——可达被终结 = FAIL；终态 final GC 后经全局槽/worker 字段复核。

来源：go#71228（cmd/compile，2025；backport #71229/#71230）。

## 不变量

1. 每次 smallS 整拷后：`dst.a/b == 期望`、`dst.ptr.id == 拷贝的 young id`、`dst.ptr` 的 canary 与 blob 指针正确——GC 前后两段校验；
2. 每次 bigS 元素整拷后：全部字段逐项 id/canary 正确（`checkBigElem`），`reflect.DeepEqual(dst, src)` 即时一致；GC 后（源已 clobber）仍一致；
3. 全局槽（gDsts/gBigs）与 worker 字段在 final GC 后复核仍一致；
4. 可达锚 finalizer 从不执行（`anchor_finalized == 0`）；
5. 固定轮数时每 worker 恰好 `STRESS_FIXED_ROUNDS` 轮；`copies == copyReps×fixed×workers`、`elem_copies == elemReps×fixed×workers`；`started == done == workers`；
6. `-race` 构建下必须干净（gWbStore 原子化；全局槽每 worker 独占）；
7. 收尾 quiesce 后 goroutine 回基线（+4 容差）；
8. 最后一行 `STRESS PASS b10_gc_struct_copy_wb`。

## 参数

| 变量 | 默认 | 说明 |
|---|---|---|
| `STRESS_SECONDS` | 60 | 运行时长；`0`=固定轮数 |
| `STRESS_WORKERS` | 4 | worker 数（≤32）；soak 下 GOMAXPROCS=2 复刻原条件 |
| `STRESS_HEARTBEAT` | 5 | 心跳间隔（秒），6 个周期无进展 → FAIL |
| `UAF_SEED` | 1 | canary 种子，失败输出带出 |
| `STRESS_FIXED_ROUNDS` | 32 | `seconds=0` 时每 worker 轮数 |
| `STRESS_CRASH_FILE` | runner 注入 | `debug.SetCrashOutput` 落盘路径 |

每轮每 worker：`copyReps=64` 次 smallS 整拷（每拷前后各 1 GC）、`elemReps=32` 次 bigS 元素整拷；GC churn goroutine 持续叠加。

## 失败判读

- 崩溃（`found pointer to free object` / `marked free object in span` / zombie report）：漏写屏障的经典现形（dst.ptr 指向已回收 T 被扫到）——**即命中**（window/gccheckmark 下最敏感）；
- `dst.ptr nil` / `dst.ptr.id=... want=...` / `T canary mismatch`：young 被回收后复用或指向错对象（`post.copy|global.small|final.*` 指明段位）；
- `dst strings ...`：整拷漏字符串字段（拷贝路径损坏）；
- `big.<field> nil / id=... want=...`：bigS 元素整拷漏槽（typedmemmove 面）；
- `element copy deep-equal failed`：整拷即时不一致（漏字段/写错）；
- `reachable anchor was finalized`：可达老对象被终结（可达性/晋升错误）；
- `T blob 指针损坏`：T 内部指针损坏（512B 面）；
- `phase=watchdog`：心跳停滞（无进展），附全栈；
- `goroutine leak`：收尾 goroutine 未回基线；
- 只在 clobberfree/soak/window 下失败：漏屏障/UAF；base 也失败多为拷贝逻辑错误。

## 运行

```bash
SUITE=stress FILTER=b10 STRESS_SECONDS=60 PROFILES=soak,soak-single ./run.sh
SUITE=stress FILTER=b10 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=8 PROFILES=base,clobberfree ./run.sh
BUILD_FLAGS=-race SUITE=stress FILTER=b10 STRESS_SECONDS=0 STRESS_FIXED_ROUNDS=3 PROFILES=base ./run.sh
```
