# 第九批（c01–c12）：b02/b12 命中根因的机制面延续 + 四路检索剩余缺口

> 依据 `search_{llvm_uaf,jit_gc_bugs,gc_uaf,gccgo_uaf}.md` 四路检索与 b01–b12 实测（CoreGoLLVM 上 **b02 DSE/lifetime 删活存**、**b12 atomic 结果寄存器 GC 窗口** 均已确定性命中）。
> 本批原则：① 每一条 b 系列已覆盖机制面，本批给出**变体或同面新机制**，延续覆盖不缩水；② 优先补四路检索标注的 P0/P1 未覆盖缺口；③ 全部 UAF 相关（L17/L18 为主维度，L11/L02/L06/L13 交叉）；④ 官方 Go 合法程序（oracle 必须全绿），CoreGo 上任何崩溃/canary 失配即命中。

| ID | 场景 | 来源 | 机制 | 延续的 b 面 |
|---|---|---|---|---|
| c01 | llvm_ptr_equality | LLVM#45725/#57725（rust#107975 用 **LLVM 15.0.7** 复现） | StackColoring 槽合并后两栈对象同址，但优化把 `icmp eq` 判不等 → "相等指针比较不相等" → 死对象当活对象用 | b01（lifetime/槽复用面） |
| c02 | llvm_init_sink_safepoint | .NET#133754 + LLVM#241287 同面 | if-conversion/指令调度把槽初始化下沉过 safepoint，GC 扫到残留陈旧指针的已报活槽（b02 根因同面：优化移动初始化/删除写跨 GC 点） | b02（DSE/lifetime 删活存） |
| c03 | llvm_wide_store_slot | .NET#138484/#135523 | 16B 宽存储（对存/向量）覆盖相邻指针槽，GC 落半写窗口 → 槽损坏 | b10（拷贝写屏障面，槽粒度） |
| c04 | llvm_jumptable_stackmap | SpiderMonkey#825966（跳转表目标无 safepoint 条目） | 大 switch 跳转表目标处 pcdata 条目缺失 → GC 用错栈图 | x10（pcdata 边界） |
| c05 | llvm_loopcarry_escaped | LLVM#233212（LCSSA×MSSA×lifetime） | 循环体声明+取址逃逸，循环出口后经转义指针读 + GC；lifetime 标记在循环出口错误关闭 | b02（lifetime.end 放置面） |
| c06 | gc_cas_retry_reg | .NET#135525（b12 变体） | CAS 重试循环 comparand 仅存寄存器 + 重试窗口被 GC 打中 → comparand 被回收 | b12（atomic 寄存器窗口，命中面强化） |
| c07 | gc_devirt_stale_type | go#43292/#78404 | 接口被 chan/select 重赋值后 devirt 按陈旧类型直接调用 → 调错方法 | b03（itab 派发面） |
| c08 | gc_esc_selfassign | go#83504 | 逃逸分析把 `b.buf=b.buf[:]` 判 no-op self-assign，忽略同句 retarget 闭包改指 global → backing 留栈 → 悬空 | w06/b11（逃逸/地址重写面） |
| c09 | gc_wb_flag_window | go#83238 | WB 标志 load/test 之间抢占窗口（官方 amd64 免疫；CoreGo 后端若拆指令 → 差分面） | b10（WB 面） |
| c10 | gc_append_selfalias | go#83501/#81612 | 就地 append 目标=自身元素（header 先写/元素覆盖）+ `&s[i].F` memo 别名 → 静默错值 | b11（指针地址重写面） |
| c11 | gccgo_wb_dirtyslot | gccgo#25867 同族 + gofrontend WB 前端插入 | 脏栈铺垫后对从未写过的含指针 struct 槽首写指针字段（触发前端 WB）+ 立即 GC → 保守扫描误标/漏标 | b10（WB 面） |
| c12 | gccgo_syscall_block_scan | gofrontend 精确栈扫描三通路之信号通路 | 深帧持指针 goroutine 阻塞于 raw syscall，期间 GC 风暴走信号 handler 展开扫描；展开失败 = 漏根 → canary 失配 | b09（GC 窗口面） |

## 探针与惯例（沿用既有场景）

- canary magic（nodeMagic/seed）、dirtyRec 脏栈预热、pinStack+warmStack 钉栈、quiesce + goroutine 基线、心跳/watchdog、`STRESS PASS <name>` 末行；
- 参数：`STRESS_SECONDS` / `STRESS_WORKERS` / `UAF_SEED` / `STRESS_FIXED_ROUNDS` / `STRESS_HEARTBEAT`；window profile 必跑；
- 仅标准库；c12 用 `syscall` 原始 read 长阻塞（unix）；c04/c01/c02/c03/c05/c10 无 requires；c07/c09/c11 无 requires；全部无 cgo。

## 验收

固定轮数 + 3s soak/window + `-race` 全绿（官方 Go 1.24.x）；任意 FAIL/崩溃即命中；提交后 STRESS_MATRIX 重生成。
