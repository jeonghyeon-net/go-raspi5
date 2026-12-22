//go:build tamago

// IRQ entry for every core: GIC-400 CPU interface at 0x10_7fff_a000.

#include "go_asm.h"
#include "textflag.h"

#define GICC $0x107fffa000
#define TICK 13500	// 250 µs at 54 MHz

// irq runs with IRQs masked on the core's own stack (SP_EL0, see cpuirq).
// It takes every signalled interrupt and records it in irqPending for the
// dispatcher goroutine (see HandleIRQ), woken through os/signal.Relay.
// Level-triggered sources are silenced until their handler has run: the
// core's timer is switched off, SPIs are masked.
//
// Up to preempt only R0-R6 and R30 may change. The assembler uses R27 to load
// or store a symbol directly, so take its address first.
TEXT ·irq(SB),NOSPLIT|NOFRAME,$0
	MSR	$0, SPSel
	SUB	$96, RSP
	STP	(R0, R1), 16(RSP)
	STP	(R2, R3), 32(RSP)
	STP	(R4, R5), 48(RSP)
	STP	(R6, R30), 64(RSP)
	MOVD	NZCV, R0
	STP	(R0, ZR), 80(RSP)	// 88: not 0 to call safePoint
	MOVD	GICC, R4
next:
	MOVWU	12(R4), R5		// GICC_IAR
	AND	$0x3ff, R5, R6
	CMP	$1020, R6
	BHS	done
	MRS	MPIDR_EL1, R0		// irqCount[core]++
	UBFX	$8, R0, $2, R0
	MOVD	$·irqCount(SB), R1
	ADD	R0<<6, R1, R1
	MOVD	(R1), R2
	ADD	$1, R2
	MOVD	R2, (R1)
	CMP	$27, R6
	BEQ	tick
	CMP	$const_preemptSGI, R6
	BEQ	kick
	CMP	$30, R6
	BNE	2(PC)
	MSR	ZR, CNTP_CTL_EL0	// EL1 physical timer: off
	CMP	$32, R6
	BLO	pend
	MOVD	$1, R0			// SPI: GICD_ICENABLER
	LSLW	R6, R0, R0
	LSR	$5, R6, R1
	MOVD	$(const_gicd+0x180), R2
	MOVW	R0, (R2)(R1<<2)
pend:
	MOVD	$1, R0			// irqPending |= 1 << id
	LSL	R6, R0, R0
	LSR	$6, R6, R1
	MOVD	$·irqPending(SB), R2
	ADD	R1<<3, R2, R2
	LDORALD	R0, (R2), ZR
	MOVD	$const_irqSignal, R0
	MOVD	R0, 8(RSP)
	CALL	os∕signal·Relay(SB)
	SEV				// idle cores: look for the dispatcher
	MOVD	$·idling(SB), R0
	MOVWU	(R0), R0
	CBNZ	R0, eoi
	MOVD	R4, 88(RSP)		// none is idle: maybe this one can
eoi:
	MOVW	R5, 16(R4)		// GICC_EOIR
	B	next
tick:
	MOVD	$TICK, R0
	MSR	R0, CNTV_TVAL_EL0
kick:
	MOVD	R4, 88(RSP)
	B	eoi
done:
	MOVD	88(RSP), R0
	CBNZ	R0, preempt
out:
	MOVD	80(RSP), R0
	MOVD	R0, NZCV
	LDP	64(RSP), (R6, R30)
	LDP	48(RSP), (R4, R5)
	LDP	32(RSP), (R2, R3)
	LDP	16(RSP), (R0, R1)
	ADD	$96, RSP
	MSR	$1, SPSel
	ERET

// preempt asks safePoint, on the stack of the M's gsignal, whether the
// interrupted goroutine can be preempted, and if so lets it continue in
// runtime.asyncPreempt as if it had called that from the resume point.
preempt:
	SUB	$688, RSP
	STP	(R7, R8), 0(RSP)
	STP	(R9, R10), 16(RSP)
	STP	(R11, R12), 32(RSP)
	STP	(R13, R14), 48(RSP)
	STP	(R15, R16), 64(RSP)
	STP	(R17, R19), 80(RSP)
	STP	(R20, R21), 96(RSP)
	STP	(R22, R23), 112(RSP)
	STP	(R24, R25), 128(RSP)
	STP	(R26, R27), 144(RSP)
	STP	(g, R29), 160(RSP)
	ADD	$176, RSP, R7
	FSTPQ	(F0, F1), (R7)
	FSTPQ	(F2, F3), 32(R7)
	FSTPQ	(F4, F5), 64(R7)
	FSTPQ	(F6, F7), 96(R7)
	FSTPQ	(F8, F9), 128(R7)
	FSTPQ	(F10, F11), 160(R7)
	FSTPQ	(F12, F13), 192(R7)
	FSTPQ	(F14, F15), 224(R7)
	FSTPQ	(F16, F17), 256(R7)
	FSTPQ	(F18, F19), 288(R7)
	FSTPQ	(F20, F21), 320(R7)
	FSTPQ	(F22, F23), 352(R7)
	FSTPQ	(F24, F25), 384(R7)
	FSTPQ	(F26, F27), 416(R7)
	FSTPQ	(F28, F29), 448(R7)
	FSTPQ	(F30, F31), 480(R7)
	MOVD	FPSR, R19
	MOVD	RSP, R20
	MRS	ELR_EL1, R1
	MRS	SPSR_EL1, R21
	MSR	$1, SPSel
	MOVD	RSP, R2
	MSR	$0, SPSel
	MOVD	(688+72)(R20), R3	// LR
	MOVD	g, R0
	MOVD	runtime·raspi5GM(SB), R4
	MOVD	(g)(R4), R4
	MOVD	runtime·raspi5MGsignal(SB), R5
	MOVD	(R4)(R5), g
	MOVD	runtime·raspi5StackHi(SB), R5
	MOVD	(g)(R5), R4
	SUB	$80, R4
	MOVD	R4, RSP
	STP	(R0, R1), 8(RSP)
	STP	(R2, R3), 24(RSP)
	STP	(R19, R20), 48(RSP)
	MOVD	R21, 64(RSP)
	CALL	·safePoint(SB)
	MOVD	40(RSP), R0		// resume point
	LDP	48(RSP), (R19, R20)
	MOVD	64(RSP), R21
	CBZ	R0, restore
	MOVD	(688+72)(R20), R1	// LR
	MOVD	168(R20), R2		// R29
	MSR	$1, SPSel
	SUB	$16, RSP
	MOVD	R1, (RSP)
	MOVD	R2, -8(RSP)
	MSR	$0, SPSel
	MOVD	R0, (688+72)(R20)
	MOVD	$runtime·asyncPreempt(SB), R0
	MSR	R0, ELR_EL1
restore:
	MSR	R21, SPSR_EL1
	MOVD	R20, RSP
	MOVD	R19, FPSR
	ADD	$176, RSP, R7
	FLDPQ	(R7), (F0, F1)
	FLDPQ	32(R7), (F2, F3)
	FLDPQ	64(R7), (F4, F5)
	FLDPQ	96(R7), (F6, F7)
	FLDPQ	128(R7), (F8, F9)
	FLDPQ	160(R7), (F10, F11)
	FLDPQ	192(R7), (F12, F13)
	FLDPQ	224(R7), (F14, F15)
	FLDPQ	256(R7), (F16, F17)
	FLDPQ	288(R7), (F18, F19)
	FLDPQ	320(R7), (F20, F21)
	FLDPQ	352(R7), (F22, F23)
	FLDPQ	384(R7), (F24, F25)
	FLDPQ	416(R7), (F26, F27)
	FLDPQ	448(R7), (F28, F29)
	FLDPQ	480(R7), (F30, F31)
	LDP	0(RSP), (R7, R8)
	LDP	16(RSP), (R9, R10)
	LDP	32(RSP), (R11, R12)
	LDP	48(RSP), (R13, R14)
	LDP	64(RSP), (R15, R16)
	LDP	80(RSP), (R17, R19)
	LDP	96(RSP), (R20, R21)
	LDP	112(RSP), (R22, R23)
	LDP	128(RSP), (R24, R25)
	LDP	144(RSP), (R26, R27)
	LDP	160(RSP), (g, R29)
	ADD	$688, RSP
	B	out

// func startTick() starts this core's preemption timer.
TEXT ·startTick(SB),NOSPLIT|NOFRAME,$0
	MOVD	$TICK, R0
	MSR	R0, CNTV_TVAL_EL0
	MOVD	$1, R0
	MSR	R0, CNTV_CTL_EL0
	RET

// func counter() uint64
TEXT ·counter(SB),NOSPLIT,$0-8
	ISB	$15
	MRS	CNTPCT_EL0, R0
	MOVD	R0, ret+0(FP)
	RET

// func cpuirq() sets up this core's IRQs: its irq stack, the GIC CPU
// interface, SGIs and the timer PPI enabled, IRQs unmasked. Also called
// from apel1 (no stack used).
TEXT ·cpuirq(SB),NOSPLIT|NOFRAME,$0
	MRS	MPIDR_EL1, R0
	UBFX	$8, R0, $2, R0
	ADD	$1, R0
	MOVD	$·irqStacks(SB), R1
	ADD	R0<<10, R1, R0
	AND	$~15, R0
	MSR	R0, SP_EL0
	MOVD	$const_gicd, R1
	MOVW	$(1<<30|1<<27|0xffff), R0
	MOVW	R0, 0x100(R1)		// GICD_ISENABLER0 (banked)
	MOVD	GICC, R1
	MOVW	$0xff, R0
	MOVW	R0, 4(R1)		// GICC_PMR: all priorities
	MOVW	$1, R0
	MOVW	R0, (R1)		// GICC_CTLR: enable
	MSR	$2, DAIFClr		// unmask IRQs
	RET

// func irqAddr() uint64
TEXT ·irqAddr(SB),NOSPLIT,$0-8
	MOVD	$·irq(SB), R0
	MOVD	R0, ret+0(FP)
	RET
