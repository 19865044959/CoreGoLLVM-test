# [bug] 泛型间接返回槽 `goret.actual`、byval 实参副本未进入调用点 deopt，且返回后拷贝窗口未标 unsafe，异步抢占下 GC 漏标导致 UAF（y03）

### What version of Go are you using (`goc --version`)?

<pre>
$ goc --version
CoreGoLLVM version 2.0.6 [LLVM version15.x]
$ go version
go version go1.24.1-htrunk7243 linux/amd64
</pre>

### Does this issue reproduce with the latest release?

是。已在 2.0.6、2.0.7 及 master（`c35d8e18`）上复现；本文修复基于 master。

### What operating system and processor architecture are you using (`go env`)?

<details><summary><code>go env</code> Output</summary><br><pre>
$ go env
GOARCH="amd64"
GOEXPERIMENT=""
GOOS="linux"
GOROOT="&lt;BishengGo&gt;/install"
GOVERSION="go1.24.1-htrunk7243"
GCCGO="&lt;BishengGo&gt;/build/src/goc"
GOAMD64="v1"
CC="clang"
CXX="clang++"
</pre></details>

### What did you do?

编译并运行泛型/大结构体间接返回（`goret` 内存返回槽）压测程序，开启异步抢占：

```bash
cd CoreGoLLVM-test/stress/y03_generic_ret_slot
goc -o /tmp/y03 main.go

GOGC=1 GOMAXPROCS=2 GOMEMLIMIT=256MiB \
GODEBUG=clobberfree=1,asyncpreemptoff=0 GOTRACEBACK=crash \
STRESS_SECONDS=10800 STRESS_WORKERS=16 STRESS_HEARTBEAT=5 \
/tmp/y03
```

压测程序的核心形状（完整程序见 `CoreGoLLVM-test/stress/y03_generic_ret_slot/main.go`）：

```go
type T2 struct{ P [14]*node }

type Box[T any] struct{ v T }

//go:noinline
func (b Box[T]) Get() T { return b.v }

//go:noinline
func leafT2(seed uint64, base int64, dirty bool) int64 {
    if !dirty {
        gcGate() // runtime.GC()
    }
    bv := Box[T2]{v: T2{}.fill(seed, base)}.Get()
    // ... 接口派发、buildLocal 两路 ...
    gcGate() // 返回后 GC 再消费
    bv.check(seed, base, "y03.t2.direct")
    return 3
}
```

### What did you expect to see?

`STRESS PASS y03_generic_ret_slot`，且 `checkNode` 的 canary 校验全部通过。

### What did you see instead?

进程偶发被 runtime 直接终止：

```
runtime: marked free object in span ...
fatal error: found pointer to free object
```

或压测程序报 canary 失败：

```
FAIL: phase=y03.t6.direct.P: canary mismatch id=... want=... v=... want=... (UAF/复用)
```

- 崩溃对象是 callee 刚写入 caller 返回槽的堆指针（`node`，32B）。
- 崩溃栈常见于 `T1.check` ← `leafT1` ← `victimRec`，即**调用成功返回后、caller 消费结果时**。
- 旧版本基线：约 34 分钟（T5 canary）～ 2 小时 16 分（T1 zombie）必现。
- `asyncpreemptoff=1` 时可跑满 2h+ 不崩；同步 safepoint（`runtime.GC()`）处的栈图是正确的，漏标只发生在“调用返回 → 结果拷贝完成”这一瞬间。

---

## 中文补充：根因分析（三处缺口，必须同时修）

### 缺口 1：`goret.actual` 不在调用点 deopt 里

caller 的 `goret.actual` 返回槽是**它自己那次调用的实参**，statepoint 的 liveness 把它当作“在调用点被使用”，因此不算 live-out，**不会进入调用点的 deopt bundle**。异步抢占落在返回 PC 上时，runtime 用调用点栈图扫描，看不到这个槽。

修复前：

```llvm
%goret.actual = alloca %T1, align 8, addrspace(1)
%tok = call token @llvm.experimental.gc.statepoint.p0(
    ..., ptr @main.T1.fill, ...,
    ptr addrspace(1) goret(%T1) align 8 %goret.actual,   ; 实参
    i32 0, i32 0)
  [ "deopt"( ... 其他值 ... ) ]                          ; 没有 %goret.actual
```

缺口 1 的修复（见下）让 deopt 变成：

```llvm
[ "deopt"(ptr addrspace(1) %goret.actual, i32 5, i32 2833, i32 0, ...) ]
```

### 缺口 2：返回后的拷贝经过未被栈图跟踪的临时区

**只修缺口 1 不够**（实测 deopt-only 仍在约 29 分钟 FAIL）。原因是 caller 并不是把返回槽直接搬到最终变量，而是先 `rep movsq` 到一个编译器临时区，再逐字段 load/store 到 `bv.sroa.*`。以 `leafT6` 调用 `Box[go.shape...].Get` 为例：

```asm
callq  main.Box[go.shape.struct {...}].Get
leaq   296(%rsp), %rsi          ; 源：goret.actual 返回槽（deopt 已覆盖）
leaq   2384(%rsp), %rdi         ; 目标：编译器临时区（栈图不跟踪）
movl   $37, %ecx
rep    movsq                    ; 296 字节整体拷贝
movq   2384(%rsp), %rax         ; 从临时区逐字段读出
movq   %rax, 5000(%rsp)         ; 再写到 bv.sroa.*（deopt 有，但此刻还没写）
...
```

在 `rep movsq` 之后、第一个字段写回 `bv.sroa.*` 之前，指针只存在于：

- 临时区 `2384(%rsp)`（**不在栈图里**），以及
- 寄存器（异步抢占时寄存器值不一定被保存/扫描）。

因此即使 `goret.actual` 在调用点 deopt 里，异步抢占落在这段窗口仍会漏标。官方 Go 正是用 `PCDATA $0,$-2` 把返回后的 `DUFFCOPY` 标成 unsafe point 来堵这个窗口。

### 缺口 3：byval 实参副本在 callee 侧也不被扫描

**只修缺口 1 + 2 仍不够**（实测约 2 小时 22 分钟 FAIL，`phase=y03.t2.direct.P`）。原因是泛型包装函数（如 `main.Box[go.shape.struct { P [14]*main.node }].Get`）的语义是：

```llvm
; callee: Get
define ... @main.Box[...].Get(ptr %b) {
  %goret.formal = ...
  call void @llvm.memcpy(ptr %goret.formal, ptr %b, i64 296, i1 false)
  ret void
}
```

调用方按 ABI 传入的 `%b` 是 **byval 实参**：caller 在栈上放一份实参副本，把副本地址传给 callee。这份副本的指针布局：

- **caller 侧**：它是本次调用的操作数，liveness 不算 live-out，默认不在调用点 deopt 里；
- **callee 侧**：`Get` 没有任何 statepoint，因此 `ArgsPointerMaps` / `LocalsPointerMaps` 都是空（`n=0`）。

于是 `memcpy(byval → goret.formal)` 期间，指针只存在于这份两边都不被扫描的 byval 副本里。异步抢占落在 memcpy 中间，GC 就会漏掉尚未拷贝的指针。缺口 1 只覆盖了 `goret.actual`（目标槽），没有覆盖 byval 副本（源）。

### 为什么其他“搬移”没这个问题

| 搬移类型 | 为什么一般安全 |
|---|---|
| 寄存器 → 栈 | 寄存器值在调用点 gc-live/deopt 里；栈目标是 liveness 登记的局部变量 |
| 栈 → 寄存器 | 源是活跃局部变量，在 locals map 里 |
| 栈 → 栈（同函数） | 源/目标都是源码变量，liveness 至少保证源在搬完前活着，且中间通常无 safepoint |
| 堆 → 栈 | 堆对象由堆扫描负责；栈目标是被登记的局部变量 |

核心：**其他搬移至少有一边是 liveness 认识、会进栈图的槽**。`goret.actual` 是编译器为 ABI 间接返回临时造的 alloca，不是源码变量（不是 `ir.Name`）；返回后的拷贝又引入了第二个未跟踪的临时区；callee 侧 `memcpy` 的 byval 源副本则因为 callee 无 statepoint 而两边都不被扫描。三者叠加才导致 y03。

### 官方 Go 为什么没有这个问题

1. **结果区在 caller 的 `SP` 上，被调用点 locals map 覆盖。** `pointerMap` 的 locals 索引是 `FrameOffset + stkptrsize`，位图从 `SP` 起覆盖；`getStackMap` 在返回 PC 上 `targetpc--` 退回 `CALL`，使用调用点栈图。
2. **返回后的拷贝被标 unsafe point。** `PCDATA $0,$-2` 包住 `DUFFCOPY`，拷贝完再 `PCDATA $0,$-1`。
3. **callee 的实参区有 args pointer map。** 官方 Go 的 callee 即使没有 safepoint，入口也会带 `ArgsPointerMaps`（按签名中的 byval/结果布局生成），byval 副本在 `memcpy` 期间仍可被扫描；BishengGo 的 callee 在无 statepoint 时 `ArgsPointerMaps` 为空。

另外，官方 runtime 的 `scanstack` 只扫描“能从活指针 `findObject` 找到”的 stack object。窗口期没有活指针指向结果区本身，所以**只把结果槽登记成 stack object 不够**（BishengGo 的 fix4b/fix5 实测仍 FAIL，印证了这一点）。

## 中文补充：修复建议（三处一起改）

### 修复 1：后端 deopt 映射（补缺口 1）

在 `GoStatePoints.cpp::determineDeopt` 中，对每个调用点：

1. 用 `getGoRetArgs(Call)` 取出该调用的 GoRet 实参（指向 `goret.actual` 的指针）；
2. 沿 GEP / cast 链反查到底层 alloca；
3. 若其类型含托管指针，连同 `gcprog` 一起加入 `info.DeoptArgs`。

这样调用点栈图就包含返回槽，语义等价于官方 Go 的“调用点 locals map 覆盖结果区”。

### 修复 2：把“返回 → 拷贝完成”标成 unsafe point（补缺口 2）

在 `GoMarkUnsafePoints` 中，对带 GoRet 形参的直接调用，把返回后到下一个 call（新 safepoint）之前的指令区间标成 unsafe，对应官方 Go 对 `DUFFCOPY` 的处理。

- 覆盖了 `rep movsq` 到未跟踪临时区、以及后续逐字段 load/store 的窗口。
- 过度标记是安全的，只会缩小异步抢占可停点；代价是不可抢占窗口变大，可能延迟 GC STW。
- 当前实现只识别**直接调用**；接口派发（itab 间接调用）路径暂未覆盖，后续可扩展。

### 修复 3：把 byval 指针实参副本加入调用点 deopt（补缺口 3）

在 `GoStatePoints.cpp::determineDeopt` 中，对每个调用点：

1. 遍历实参，筛出带 `ByVal` 属性、且 byval 类型含托管指针的实参；
2. 沿 GEP / cast 链反查该实参指向的底层 alloca（caller 的实参副本）；
3. 把它加入 `info.DeoptArgs`。

这样即使 callee 没有任何 statepoint，caller 的调用点栈图也能描述 byval 副本的指针布局，覆盖 `memcpy(byval → goret.formal)` 的窗口。

### 为什么不只用其中一处

- 只修 1（deopt-only）：`goret.actual` 有了，但拷贝中间态在未跟踪临时区，实测约 29 分钟 FAIL（T6）。
- 只修 1 + 2：返回槽和拷贝窗口都堵住了，但 byval 源副本在 callee 侧仍不被扫描，实测约 2 小时 22 分钟 FAIL（T2）。
- 只修 2：不扩大栈图，只是禁止在窗口内抢占；能止血，但没有把返回槽登记到正确位置。
- **三处一起**：1 让返回槽本身可被扫描，2 消除“数据只在未跟踪临时区”的窗口，3 让 byval 源副本在 callee 拷贝期间也可被扫描。

## 中文补充：修复代码

### 修复 1 + 修复 3：`src/CodeGen/LLVM/Passes/GoStatePoints.cpp`（调用点 deopt 映射）

```diff
@@ -2624,6 +2624,29 @@ static AllocaInst* FindUnderlyingAlloca(Value* V)
     return nullptr;
 }
 
+// Follow GEPs and pointer casts to the alloca a GoRet argument points into.
+// A GoRet result slot is passed as a GEP into the caller's goret.actual alloca,
+// sometimes wrapped in an addrspacecast, so neither AllocaOrAllocaStart nor a
+// plain stripPointerCasts reaches the alloca.
+static AllocaInst* FindGoRetAlloca(Value* V)
+{
+    SmallPtrSet<Value*, 8> Visited;
+    while (V && Visited.insert(V).second) {
+        if (auto* Alloca = dyn_cast<AllocaInst>(V))
+            return Alloca;
+        if (auto* GEP = dyn_cast<GetElementPtrInst>(V)) {
+            V = GEP->getPointerOperand();
+            continue;
+        }
+        if (auto* CI = dyn_cast<CastInst>(V)) {
+            V = CI->getOperand(0);
+            continue;
+        }
+        break;
+    }
+    return nullptr;
+}
+
 static bool WillRemat(Value* V)
 {
     if (AllocaOrAllocaStart(V))
@@ -4034,6 +4057,18 @@ static void determineDeopt(Function& F, MutableArrayRef<struct PartiallyConstruc
         WorkList.insert(info.LiveSet.begin(), info.LiveSet.end());
         for (const auto& Item : TrackedAddrTaken)
             WorkList.insert(Item.first);
+        // A GoRet (goret.actual) result slot is written by the callee and read
+        // by the caller after the call returns.  The return PC of a statepoint
+        // call is described by the call site's stack map, so the slot must be
+        // part of the deopt bundle: otherwise async preemption in the window
+        // between the call returning and the caller copying the results out
+        // leaves the GC blind to the heap pointers the callee just stored.
+        // Upstream Go gets this for free because its ABI result area lives in
+        // the caller's frame and is covered by the call site's locals map.
+        for (Value* GoRetArg : getGoRetArgs(Call)) {
+            if (auto* Alloca = FindGoRetAlloca(GoRetArg))
+                WorkList.insert(Alloca);
+        }
         // AddrTakenAllocas are recorded as stack objects by collectStackObjects
         // (for stack copying / PBM), but we do NOT add them all to the deopt
         // WorkList. The statepoint pass's LiveSet already tracks which allocas
```

同一位置（`determineDeopt` 的 WorkList 构建处）追加 byval 处理：

```diff
         for (Value* GoRetArg : getGoRetArgs(Call)) {
             if (auto* Alloca = FindGoRetAlloca(GoRetArg))
                 WorkList.insert(Alloca);
         }
+        // A byval argument is a pointer to the caller's copy of the argument.
+        // It is an operand of this call, so liveness excludes it from the call
+        // site's LiveSet; and a callee with no statepoints (e.g. the generic
+        // Get wrapper, which just memcpy's the byval value into the result
+        // slot) has an empty ArgsPointerMaps.  During that copy the byval copy
+        // is the only complete source of the pointers, so record it in the
+        // caller's deopt bundle; otherwise async preemption mid-copy lets the
+        // GC miss the not-yet-copied pointers.
+        for (unsigned I = 0; I < Call->arg_size(); ++I) {
+            if (!Call->paramHasAttr(I, Attribute::ByVal))
+                continue;
+            Type* T = Call->getParamByValType(I);
+            if (!T || !containsManagePointerType(T))
+                continue;
+            if (auto* Alloca = FindGoRetAlloca(Call->getArgOperand(I)))
+                WorkList.insert(Alloca);
+        }
         // AddrTakenAllocas are recorded as stack objects by collectStackObjects
```

### 修复 2：`src/CodeGen/LLVM/Passes/GoMarkUnsafePoints.cpp`

```diff
+#include <iterator>
+
 #include "golang/CodeGen/LLVM/Passes/GoLlvmPass.h"
 #include "golang/CodeGen/LLVM/Passes/GoMarkUnsafePoints.h"
 #include "llvm/CodeGen/MachineFunctionPass.h"
+#include "llvm/IR/Attributes.h"
+#include "llvm/IR/Function.h"
 #include "llvm/CodeGen/MachineInstrBuilder.h"
 #include "llvm/CodeGen/MachineModuleInfo.h"
 #include "llvm/CodeGen/Passes.h"
@@ -300,6 +304,50 @@ static void markWriteBarrierAsUnsafe(MachineBasicBlock &WriteBarrierBlk,
   }
 }
 
+// Check whether a call targets a function with a GoRet (indirect return)
+// parameter.  For such a call the callee writes the result into a caller-side
+// memory slot, and the caller then copies it out (often through a compiler
+// temporary that is not part of the caller's stack map).  Async preemption in
+// that copy window can let the GC miss the pointers the callee just stored,
+// so the window is marked unsafe, mirroring upstream Go's unsafe-point
+// marking around the post-call DUFFCOPY.
+static bool isGoRetCall(const MachineInstr &MI) {
+  if (!MI.isCall())
+    return false;
+
+  const Function *Callee = nullptr;
+  if (MI.getOperand(0).isGlobal())
+    Callee = dyn_cast<Function>(MI.getOperand(0).getGlobal());
+  if (!Callee)
+    return false;
+
+  for (unsigned I = 0; I < Callee->arg_size(); ++I)
+    if (Callee->hasParamAttribute(I, Attribute::GoRet))
+      return true;
+  return false;
+}
+
+// Mark the instructions following a GoRet call as unsafe until the next call
+// (which is a new safepoint with its own stack map) or the end of the
+// reachable block chain.  Over-marking is safe: it only shrinks the set of
+// points where async preemption may stop.
+static void markGoRetCopyWindowAsUnsafe(MachineBasicBlock &MBB,
+                                        MachineBasicBlock::iterator Start,
+                                        VisitedBlocksSet &Visited,
+                                        VisitedInstrsSet &UnsafeInstrs) {
+  if (!Visited.insert(&MBB).second)
+    return;
+
+  for (auto It = Start; It != MBB.end(); ++It) {
+    if (It->isCall())
+      return;
+    UnsafeInstrs.insert(&*It);
+  }
+
+  for (MachineBasicBlock *Succ : MBB.successors())
+    markGoRetCopyWindowAsUnsafe(*Succ, Succ->begin(), Visited, UnsafeInstrs);
+}
+
 // Mark stack resizing code in prologue as unsafe.
 // Looks for the block with two successors where one contains a morestack call.
 static bool markStackResizingPrologueAsUnsafe(MachineBasicBlock &MBB,
@@ -381,6 +429,20 @@ bool GoMarkUnsafePoints::runOnMachineFunction(MachineFunction &MF) {
     }
   }
 
+  // Case: Post-call copy window of an indirect (GoRet) return.
+  // The callee writes the result into a caller-side slot; the caller then
+  // copies it out, possibly through an untracked temporary.  Forbid async
+  // preemption from the call returning until the next safepoint.
+  for (MachineBasicBlock &MBB : MF) {
+    for (MachineInstr &MI : MBB) {
+      if (!isGoRetCall(MI))
+        continue;
+      VisitedBlocksSet Visited;
+      markGoRetCopyWindowAsUnsafe(MBB, std::next(MI.getIterator()), Visited,
+                                  UnsafeInstrs);
+    }
+  }
+
   // Case: Stack resizing code in prologue.
   for (MachineBasicBlock &MBB : MF) {
     if (markStackResizingPrologueAsUnsafe(MBB, UnsafeInstrs))
```

### 回归测试 `test/tests/LLT/fixedbugs/issue_goret_heap_memset_ir.go`

```diff
@@ -1,6 +1,7 @@
 // EXEC: goc -dump-llvm-ir -o %n.out %f 2>&1 | compare %f
 // ASSERT: regex call void @llvm\.memset\.p1\.i64\(ptr addrspace\(1\).*%goret\.formal, i8 0, i64 [0-9]+, i1 true
 // ASSERT: regex call void @llvm\.memset\.p1\.i64\(ptr addrspace\(1\).*%goret\.actual, i8 0, i64 [0-9]+, i1 true
+// ASSERT: regex "deopt"\(ptr addrspace\(1\) %goret\.actual, i32 [0-9]+, i32 [0-9]+
 
 // IR regression test for the uninitialized goret memory result slot when the
 // named result escapes to the heap.
@@ -26,6 +27,13 @@
 // result is heap-allocated.  This test asserts the prologue memset on the
 // goret slot exists; the runtime shape is covered by
 // issue_goret_heap_result_zero.go.
+//
+// The deopt assertion locks the deopt half of the fix: the call-site deopt
+// bundle must describe the goret.actual result slot.  Liveness treats the
+// slot as an operand of its own call, so it is not live-out and would
+// otherwise be missing from the call-site stack map; async preemption
+// between the call returning and the caller copying the results out would
+// then let the GC miss the heap pointers the callee just stored.
 
 package main
```

## 中文补充：验证

| 变体 | 结果 |
|---|---|
| 只修缺口 1（deopt-only） | **FAIL**：约 29 分钟，`phase=y03.t6.direct.P: canary mismatch` |
| 修复 1 + 修复 2 | **FAIL**：约 2 小时 22 分钟，`phase=y03.t2.direct.P: canary mismatch` |
| 修复 1 + 2 + 3（60s 短跑） | **PASS**：rounds=1694，canary_checks=599676 |
| 修复 1 + 2 + 3（连续 5 轮 3h 长跑） | **全部 PASS**：约 15 小时连续无失败、无崩溃签名（旧基线约 34 分钟～2 小时 16 分必现） |

长跑条件：`GOGC=1 GOMAXPROCS=2 GOMEMLIMIT=256MiB GODEBUG=clobberfree=1,asyncpreemptoff=0 GOTRACEBACK=crash STRESS_SECONDS=10800 STRESS_WORKERS=16`，每轮 3 小时，PASS 后由 supervisor 自动重启下一轮。

IR 侧确认 deopt 同时包含返回槽与 byval 副本：

```llvm
[ "deopt"(ptr addrspace(1) %goret.actual, i32 4, i32 4199695, ...) ]
[ "deopt"(ptr addrspace(1) %spillspc1, ...) ]   ; byval 实参副本
```

## 中文补充：影响面与风险

- 修复 1 仅影响带 GoRet 实参的调用点：deopt 增加一个 Direct 栈槽 + gcprog，栈图体积略增。
- 修复 3 仅影响带含指针 byval 实参的调用点：同样只增加一个 Direct 栈槽 + gcprog。
- 修复 2 会扩大不可抢占窗口（从 call 返回到下一个 call），可能延迟 GC STW；这是用少量延迟换正确性，对应官方 Go 的 DUFFCOPY 处理。
- 修复 2 当前只覆盖直接调用；接口派发（间接调用）路径未覆盖，需后续扩展（例如在 IR 层给调用加标记，或在 MI 层识别间接返回调用）。
- 更彻底但未实施的方案：给没有 statepoint 的函数也发入口 `ArgsPointerMaps`（按签名中的 byval/GoRet 布局），而不是只依赖 caller 侧 deopt 补。当前三处修复已通过 15 小时长跑，暂不引入该改动。
- 不改变 callee 侧 ABI、不改变帧布局、不改变现有 stack object 记录。
- 入口 volatile 清零是配套前提（保证 callee 写入前扫描安全），已在 master 的 `f272aa80` 系列修复中。

## 相关文档

- `BishengGo/docs/y03_goret_uaf_explained.md`：问题、官方 Go 对照、修复策略的通俗解释。
- `CoreGoLLVM-test/stress/y03_generic_ret_slot/main.go`：稳定复现程序。