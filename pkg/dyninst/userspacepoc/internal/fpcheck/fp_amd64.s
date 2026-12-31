#include "textflag.h"

TEXT ·SavedFP(SB), NOSPLIT|NOFRAME, $0-8
	MOVQ (BP), AX
	SUBQ BP, AX
	MOVQ AX, ret+0(FP)
	RET
