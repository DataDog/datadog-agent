#include "textflag.h"

// func callC(fn, stack uintptr) int64
TEXT ·callC(SB),NOSPLIT,$0-24
	MOVQ fn+0(FP), AX
	MOVQ stack+8(FP), CX
	MOVQ SP, BX // Callee-saved in the C ABI.
	MOVQ CX, SP
	CALL AX
	MOVQ BX, SP
	MOVLQSX AX, AX
	MOVQ AX, ret+16(FP)
	RET
