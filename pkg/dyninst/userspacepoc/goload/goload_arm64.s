#include "textflag.h"

// func callC(fn, stack uintptr) int64
// The frame saves LR across the call. R19 and R20 are callee-saved in the C
// ABI.
TEXT ·callC(SB),NOSPLIT,$16-24
	MOVD fn+0(FP), R1
	MOVD stack+8(FP), R2
	MOVD RSP, R19
	MOVD R29, R20
	MOVD R2, RSP
	BL (R1)
	MOVD R20, R29
	MOVD R19, RSP
	SXTW R0, R0
	MOVD R0, ret+16(FP)
	RET
