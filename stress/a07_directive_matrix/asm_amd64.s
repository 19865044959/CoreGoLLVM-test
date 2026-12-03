//go:build amd64

#include "textflag.h"
#include "funcdata.h"

// A07: //go:noescape 声明函数的 ABI0 汇编实现（与无指令对照 asmControlProbe 同体）。
// ABI0 布局：p+0(FP) x+8(FP) ret+16(FP)，frame $8-24。
// p 只由 args 区保活（GO_ARGS）；CALL helperA07（GC×2 + 同尺寸批量分配）后从 FP
// 重读 p 并读 id(0)/v(8) 两个字段——任何部分损坏都会改变返回值。局部槽无指针
// （NO_LOCAL_POINTERS），helper 返回值经 0(SP) 透传（ABI0 结果约定）。

TEXT ·asmNoescapeProbe(SB), NOSPLIT, $8-24
	GO_ARGS
	NO_LOCAL_POINTERS
	CALL ·helperA07(SB)
	MOVQ 0(SP), BX
	MOVQ p+0(FP), AX
	MOVQ (AX), CX
	ADDQ CX, BX
	MOVQ 8(AX), CX
	ADDQ CX, BX
	MOVQ x+8(FP), CX
	ADDQ CX, BX
	MOVQ BX, ret+16(FP)
	RET

TEXT ·asmControlProbe(SB), NOSPLIT, $8-24
	GO_ARGS
	NO_LOCAL_POINTERS
	CALL ·helperA07(SB)
	MOVQ 0(SP), BX
	MOVQ p+0(FP), AX
	MOVQ (AX), CX
	ADDQ CX, BX
	MOVQ 8(AX), CX
	ADDQ CX, BX
	MOVQ x+8(FP), CX
	ADDQ CX, BX
	MOVQ BX, ret+16(FP)
	RET
