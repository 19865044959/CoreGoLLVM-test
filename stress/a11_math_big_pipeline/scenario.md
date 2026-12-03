---
id: a11_math_big_pipeline
priority: P1
covers: [L05, L13]
requires: []
default_seconds: 60
max_workers: 8
---

# 场景

math/big 深度管线（stdlib 全覆盖空白；limbs []Word 是指针对象）。1024/2048-bit big.Int 链式 Mul/Exp/GCD/DivMod，结果跨 GC 复核；**别名写**（`x.Mul(x,y)`、`z.GCD(nil,nil,a,b)`、`b.Div(b,d)`）；big.Rat/float、SetBytes/Text 往返、`int64`↔big 边界（1<<62）；多 goroutine 共享只读 big + GC。

**来源**：`docs/research/audit_stdlib_surface.md`（math/big 零覆盖）。

## 不变量

1. 所有算术结果 == 独立参考（roundtrip 恒等式：`x*inv(x) mod p == 1`、`a%b` 恒等式）；
2. 结果逐位一致（Text 比较）；别名写正确（接收者即源）；
3. GC 后内容不变；goroutine 基线。

## 失败判读

- 算术错/Text 不一致：limbs 指针在 GC/别名写路径被破坏（写屏障/liveness 错误）；
- 崩溃：limbs 数组被回收。

## 参数

`STRESS_SECONDS`/`STRESS_WORKERS`/`STRESS_FIXED_ROUNDS`/`UAF_SEED`/`STRESS_HEARTBEAT`。

## 运行

```bash
SUITE=stress FILTER=a11 STRESS_SECONDS=60 PROFILES=soak,window ./run.sh
```
