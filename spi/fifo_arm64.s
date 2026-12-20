//go:build tamago

#include "textflag.h"

// func load4(addr uintptr) (a, b uint64)
TEXT ·load4(SB),NOSPLIT,$0-24
	MOVD	addr+0(FP), R0
	LDP	(R0), (R1, R2)
	DMB	$1			// oshld
	STP	(R1, R2), a+8(FP)
	RET
