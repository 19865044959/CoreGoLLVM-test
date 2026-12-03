---
id: a13_slices_sortfunc_delete
priority: P2
covers: [L13, L06, L11]
requires: []
default_seconds: 60
max_workers: 8
---

# 场景

slices 泛型函数：`slices.SortFunc([]*Big, cmp)`（比较器闭包捕获全局/局部对象且比较器内触发 runtime.GC()——pdqsort 进行中，内部 unsafe 指针算术被 GC 打断）；`SortFunc([]Big)`（272B 大值搬移，typedmemmove 面，key 可重复）；BinarySearchFunc、Delete 重叠、CompactFunc、Insert 头/中/尾/扩容/空、Clone 浅拷贝共享身份。

**来源**：`docs/research/audit_stdlib_surface.md`（slices 零覆盖）；泛型实例化 + pdqsort 内部 unsafe 是 miscompile 敏感面。

## 不变量

1. 排序严格有序（nil 最前，其后 keyPrime 严格递增；key 互异）；
2. 元素身份集合不变（多重集等价）；排序跨 GC 保持（final 复核用同一 off）；
3. Delete/Compact/Insert 长度与内容精确；Clone 共享元素身份且 GC 后双方有效；
4. 比较器捕获对象不被 GC 破坏。

## 失败判读

- 失序/身份错：pdqsort 或 typedmemmove 路径被破坏；
- 崩溃：元素指针在排序中丢失。

## 参数

`STRESS_SECONDS`/`STRESS_WORKERS`/`UAF_SEED`/`STRESS_HEARTBEAT`。

## 运行

```bash
SUITE=stress FILTER=a13 STRESS_SECONDS=60 PROFILES=soak,window ./run.sh
```
