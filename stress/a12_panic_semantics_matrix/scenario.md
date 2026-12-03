---
id: a12_panic_semantics_matrix
priority: P1
covers: [L17, L18]
requires: []
default_seconds: 60
max_workers: 8
---

# 场景

panic 语义矩阵：`panic(nil)`（Go 1.21 后 recover 得 `*runtime.PanicNilError`）、panic(*T)、panic(大结构 264B+ 含指针)、panic(error 实现) 各自 recover 后类型断言 + canary + 展开中 GC；recover 值断言失败路径；panic 值在 panic 时固定（defer 修改原变量不影响）；多 goroutine 同时 panic/recover。

**来源**：`docs/research/audit_frontend_types.md`（panic 值语义矩阵）；与 u08（展开帧内容）/x05（Goexit）区分——本场景专打 panic 值本身。

## 不变量

1. 每种 panic 值 recover 后类型/内容精确（含 PanicNilError 语义）；
2. 非 comma-ok 类型断言失败路径 panic `*runtime.TypeAssertionError` 且文本含目标类型；
3. 展开路径 GC 不破坏 panic 值；每个 panic 均被 recover（总账守恒）；
4. goroutine 回基线。

## 失败判读

- 断言类型/内容错：panic 值在展开中损坏（栈映射错误）；
- recover 未捕获：panic 路径异常；
- 崩溃：panic 值指针被 GC 回收。

## 参数

`STRESS_DEPTH`（默认 96）、`STRESS_SECONDS`/`STRESS_WORKERS`/`UAF_SEED`/`STRESS_HEARTBEAT`。

## 运行

```bash
SUITE=stress FILTER=a12 STRESS_SECONDS=60 PROFILES=soak,window ./run.sh
```
