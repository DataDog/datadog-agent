#include "textflag.h"

TEXT ·SavedFP(SB), NOSPLIT|NOFRAME, $0-8
	MOVD (R29), R0
	SUB R29, R0, R0
	MOVD R0, ret+0(FP)
	RET
