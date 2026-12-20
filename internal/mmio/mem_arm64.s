//go:build tamago

#include "textflag.h"

// func load(addr uintptr) uint32
TEXT ·load(SB),NOSPLIT,$0-12
	MOVD	addr+0(FP), R0
	MOVWU	(R0), R1
	DMB	$1			// oshld
	MOVW	R1, ret+8(FP)
	RET

// func store(addr uintptr, v uint32)
TEXT ·store(SB),NOSPLIT,$0-12
	MOVD	addr+0(FP), R0
	MOVWU	v+8(FP), R1
	DMB	$2			// oshst
	MOVW	R1, (R0)
	RET
