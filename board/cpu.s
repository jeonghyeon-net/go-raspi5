//go:build tamago

// Raspberry Pi 5 entry: the firmware (or QEMU raspi5b) enters at EL2 with
// the MMU off. Drop to EL1, turn on the MMU and caches, point SP at the top
// of RAM and start the Go runtime. Built with the tamago `linkcpuinit` tag,
// replacing arm64/init.s. Secondary cores enter at apstart (smp.go).

#include "go_asm.h"
#include "textflag.h"

TEXT cpuinit(SB),NOSPLIT|NOFRAME,$0
	MRS	CNTPCT_EL0, R5		// entry time, see EntryTime
	MOVD	$·entry(SB), R6
	MOVD	R5, (R6)
	MOVD	$·el1(SB), R1
	B	toel1<>(SB)

// toel1 continues at R1 in EL1h, dropping from EL2 if needed (uses R0).
TEXT toel1<>(SB),NOSPLIT|NOFRAME,$0
	MRS	CurrentEL, R0
	CMP	$8, R0			// EL2
	BEQ	drop
	B	(R1)
drop:
	MOVD	$(1<<31), R0		// HCR_EL2.RW: EL1 is AArch64
	WORD	$0xd51c1100		// msr hcr_el2, x0
	MOVD	$3, R0			// EL1 may use the physical counter/timer
	WORD	$0xd51ce100		// msr cnthctl_el2, x0
	MOVD	$0, R0
	WORD	$0xd51ce060		// msr cntvoff_el2, x0
	MOVD	$0x33ff, R0		// no FP/SIMD traps to EL2
	WORD	$0xd51c1140		// msr cptr_el2, x0
	MRS	PMCR_EL0, R0		// EL1 has all of the event counters
	UBFX	$11, R0, $5, R0
	WORD	$0xd51c1120		// msr mdcr_el2, x0
	MOVD	$0x30d00800, R0		// SCTLR_EL1 RES1 bits, MMU/caches off
	WORD	$0xd5181000		// msr sctlr_el1, x0
	MOVD	$0x3c5, R0		// EL1h, DAIF masked
	WORD	$0xd51c4000		// msr spsr_el2, x0
	WORD	$0xd51c4021		// msr elr_el2, x1
	ISB	$15
	ERET

TEXT ·el1(SB),NOSPLIT|NOFRAME,$0
	MOVD	runtime∕goos·RamStart(SB), R1

	// Turn the MMU and caches on before the runtime starts: uncached, its
	// own page table setup takes 12 ms on a Pi 5. One L1 table of 1 GiB
	// blocks at RamStart+0x1000: the first Normal write-back, those where
	// more memory can be left to findMemory, the others Device-nGnRnE and
	// execute-never. tamago replaces it in Hwinit0.
	ADD	$0x1000, R1, R4
	MOVD	$0x705, R5		// block, AF, inner shareable, MAIR attr 1
	MOVD	R5, (R4)
	MOVD	$0x0060000000000401, R5	// block, AF, MAIR attr 0, UXN/PXN
	MOVD	$1, R6
more:
	MOVD	ZR, (R4)(R6<<3)
	ADD	$1, R6
	CMP	$64, R6
	BNE	more
map:
	ORR	R6<<30, R5, R7
	MOVD	R7, (R4)(R6<<3)
	ADD	$1, R6
	CMP	$512, R6
	BNE	map
	MOVD	$0xff00, R0		// attr 1: Normal WB, attr 0: Device-nGnRnE
	MSR	R0, MAIR_EL1
	MOVD	$0x200803519, R0	// TCR as tamago's: 39-bit VA, 4 KiB, WB walks
	MSR	R0, TCR_EL1
	MSR	R4, TTBR0_EL1
	MOVD	$0x94, R0		// event stream every 512 ticks wakes WFE
	MSR	R0, CNTKCTL_EL1
	ISB	$15
	TLBI	VMALLE1
	DSB	$15
	ISB	$15
	MRS	SCTLR_EL1, R0
	ORR	$(1<<12|1<<2|1), R0	// I, C, M
	MSR	R0, SCTLR_EL1
	ISB	$15

	// Go code that needs no runtime: g0 without a stack limit
	MOVD	$(3<<20), R0		// CPACR_EL1.FPEN: FP/SIMD on
	MSR	R0, CPACR_EL1
	ISB	$15
	MOVD	$runtime·g0(SB), g
	MOVD	$·bootStack+8160(SB), R0
	AND	$~15, R0
	MOVD	R0, RSP
	BL	·findMemory(SB)
	DSB	$15
	ISB	$15

	MOVD	runtime∕goos·RamStart(SB), R1
	MOVD	runtime∕goos·RamSize(SB), R2
	MOVD	runtime∕goos·RamStackOffset(SB), R3
	ADD	R2, R1, R1
	SUB	R3, R1, R1
	MOVD	R1, RSP
	B	_rt0_tamago_start(SB)

// apstart is where PSCI CPU_ON starts a secondary core, with R0 = *task.
TEXT ·apstart(SB),NOSPLIT|NOFRAME,$0
	MOVD	R0, R19
	MOVD	$apel1<>(SB), R1
	B	toel1<>(SB)

// apel1 takes on the boot core's MMU and vectors and runs the task's M.
TEXT apel1<>(SB),NOSPLIT|NOFRAME,$0
	MOVD	0(R19), R0
	MSR	R0, MAIR_EL1
	MOVD	8(R19), R0
	MSR	R0, TCR_EL1
	MOVD	16(R19), R0
	MSR	R0, TTBR0_EL1
	MOVD	24(R19), R0
	MSR	R0, VBAR_EL1
	MOVD	$(3<<20), R0		// CPACR_EL1.FPEN: FP/SIMD on
	MSR	R0, CPACR_EL1
	MOVD	$0x94, R0
	MSR	R0, CNTKCTL_EL1
	ISB	$15
	TLBI	VMALLE1
	DSB	$15
	ISB	$15
	MOVD	32(R19), R0
	MSR	R0, SCTLR_EL1
	ISB	$15
	MOVD	40(R19), R0
	MOVD	R0, RSP
	MOVD	48(R19), g
	BL	·cpuirq(SB)		// from here on safePoint may run
	BL	·startTick(SB)
	BL	·startCounters(SB)
	MOVD	56(R19), R0
	CALL	(R0)
halt:
	WFE
	B	halt

// func sysregs(t *task)
TEXT ·sysregs(SB),NOSPLIT,$0-8
	MOVD	t+0(FP), R1
	MRS	MAIR_EL1, R0
	MOVD	R0, 0(R1)
	MRS	TCR_EL1, R0
	MOVD	R0, 8(R1)
	MRS	TTBR0_EL1, R0
	MOVD	R0, 16(R1)
	MRS	VBAR_EL1, R0
	MOVD	R0, 24(R1)
	MRS	SCTLR_EL1, R0
	MOVD	R0, 32(R1)
	RET

// func cpuOn(mpidr uint64, t *task) uint64
TEXT ·cpuOn(SB),NOSPLIT,$0-24
	MOVD	$0xc4000003, R0		// PSCI CPU_ON (SMC64)
	MOVD	mpidr+0(FP), R1
	MOVD	$·apstart(SB), R2
	MOVD	t+8(FP), R3
	WORD	$0xd4000003		// smc #0
	MOVD	R0, ret+16(FP)
	RET

// func startCounters() has this core count the events of type Counters.
TEXT ·startCounters(SB),NOSPLIT|NOFRAME,$0
	MOVD	$0x08, R0		// INST_RETIRED
	MSR	R0, PMEVTYPER0_EL0
	MOVD	$0x24, R0		// STALL_BACKEND
	MSR	R0, PMEVTYPER1_EL0
	MOVD	$0x03, R0		// L1D_CACHE_REFILL
	MSR	R0, PMEVTYPER2_EL0
	MOVD	$0x17, R0		// L2D_CACHE_REFILL
	MSR	R0, PMEVTYPER3_EL0
	MOVD	$0x2a, R0		// L3D_CACHE_REFILL
	MSR	R0, PMEVTYPER4_EL0
	MOVD	$0x34, R0		// DTLB_WALK
	MSR	R0, PMEVTYPER5_EL0
	MSR	ZR, PMCCFILTR_EL0
	MOVD	$(1<<31|0x3f), R0
	MSR	R0, PMCNTENSET_EL0
	MOVD	$(1<<6|7), R0		// 64-bit cycles; reset, enable
	MSR	R0, PMCR_EL0
	RET

// func count(c *Counters)
TEXT ·count(SB),NOSPLIT,$0-8
	MOVD	c+0(FP), R1
	ISB	$15
	MRS	PMCCNTR_EL0, R0
	MOVD	R0, Counters_Cycles(R1)
	MRS	PMEVCNTR0_EL0, R0
	MOVW	R0, Counters_Instructions(R1)
	MRS	PMEVCNTR1_EL0, R0
	MOVW	R0, Counters_Stalled(R1)
	MRS	PMEVCNTR2_EL0, R0
	MOVW	R0, Counters_L1(R1)
	MRS	PMEVCNTR3_EL0, R0
	MOVW	R0, Counters_L2(R1)
	MRS	PMEVCNTR4_EL0, R0
	MOVW	R0, Counters_L3(R1)
	MRS	PMEVCNTR5_EL0, R0
	MOVW	R0, Counters_Walks(R1)
	RET

// func mpidr() uint64
TEXT ·mpidr(SB),NOSPLIT,$0-8
	MRS	MPIDR_EL1, R0
	MOVD	R0, ret+0(FP)
	RET

// func wfe()
TEXT ·wfe(SB),NOSPLIT,$0
	WFE
	RET

// func sev()
TEXT ·sev(SB),NOSPLIT,$0
	DSB	$15
	SEV
	RET

// func psci(fn uint64)
TEXT ·psci(SB),NOSPLIT,$0-8
	MOVD	fn+0(FP), R0
	WORD	$0xd4000003		// smc #0
	RET

// func setMAIR(v uint64)
TEXT ·setMAIR(SB),NOSPLIT,$0-8
	MOVD	v+0(FP), R0
	MSR	R0, MAIR_EL1
	ISB	$15
	RET

// func flushInstructions()
TEXT ·flushInstructions(SB),NOSPLIT,$0
	WORD	$0xd508711f		// ic ialluis
	DSB	$15
	ISB	$15
	RET
