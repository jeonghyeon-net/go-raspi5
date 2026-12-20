//go:build tamago

// Package board runs Go on a Raspberry Pi 5 without an operating system. It
// starts the Go runtime on all four cores and gives drivers interrupts, DMA
// memory and the VideoCore firmware. Programs that use none of its functions
// import it for its side effects:
//
//	import _ "github.com/jeonghyeon-net/go-raspi5/board"
package board

import (
	"runtime/goos"
	"time"
	"unsafe"

	"github.com/usbarmory/tamago/arm64"

	"github.com/jeonghyeon-net/go-raspi5/internal/mmio"
)

// The image is loaded at 0x200000 and its Go text linked at 0x210000. The
// runtime owns the memory up to ramEnd, the DMA memory follows (dma.go).
//
//go:linkname ramStart runtime/goos.RamStart
var ramStart uint = 0x200000

//go:linkname ramSize runtime/goos.RamSize
var ramSize uint = ramEnd - 0x200000

//go:linkname ramStackOffset runtime/goos.RamStackOffset
var ramStackOffset uint = 0x100

const (
	uart10 = 0x10_7d00_1000           // PL011 debug UART (9.216 MHz clock)
	gioAON = mmio.Mem(0x10_7d51_7c00) // brcmstb always-on GPIO, bank 0
	pm     = 0x10_7d20_0000           // power management, watchdog
)

// CPU is the Cortex-A76 boot core.
var CPU = &arm64.CPU{}

func reg(addr uintptr) *uint32 { return (*uint32)(unsafe.Pointer(addr)) }

func psci(fn uint64)

//go:linkname printk runtime/goos.Printk
//go:nosplit
func printk(c byte) {
	for *reg(uart10 + 0x18)&(1<<5) != 0 { // FR.TXFF
	}
	*reg(uart10) = uint32(c)
	logByte(c)
}

func counter() uint64

// The runtime's hooks are nosplit, which also keeps them from being preempted.
//
//go:linkname nanotime runtime/goos.Nanotime
//go:nosplit
func nanotime() int64 {
	return int64(float64(counter())*CPU.TimerMultiplier) + CPU.TimerOffset
}

//go:linkname hwinit1 runtime/goos.Hwinit1
func hwinit1() {
	CPU.Init()
	CPU.EnableCache()
	CPU.InitGenericTimers(0, 0)

	// keep the firmware's UART10 setup, else 115200 8N1 from 9.216 MHz
	if *reg(uart10 + 0x30)&1 == 0 {
		*reg(uart10 + 0x24) = 5     // IBRD
		*reg(uart10 + 0x28) = 0     // FBRD
		*reg(uart10 + 0x2c) = 0x70  // 8N1, FIFOs
		*reg(uart10 + 0x30) = 0x301 // UARTEN | TXE | RXE
	}

	goos.Exit = func(int32) { exit() }
	initClock()
	initDMA()
	initIRQ()
	initSMP()
}

// Watchdog resets the board unless it is called again within d (at most
// 15 s); 0 stops it. The BCM2712 PM watchdog counts 65536 ticks a second.
func Watchdog(d time.Duration) {
	const pass = 0x5a000000
	if d == 0 {
		*reg(pm + 0x1c) = pass | 0x102 // RSTC: reset off
		return
	}
	*reg(pm + 0x24) = pass | uint32(d*65536/time.Second)&0xfffff // WDOG
	*reg(pm + 0x1c) = pass | *reg(pm + 0x1c)&^0x30 | 0x20        // RSTC: full reset
}

// PowerOff turns the board off (PSCI SYSTEM_OFF). Returning from main does
// the same.
func PowerOff() { psci(0x84000008) }

// Reboot resets the board (PSCI SYSTEM_RESET).
func Reboot() { psci(0x84000009) }

// ACTLED lights (true) or clears the green ACT LED: gio_aon 9, active low.
func ACTLED(on bool) {
	if on {
		mmio.Clear(gioAON, 0x04, 1<<9) // DATA
	} else {
		mmio.Set(gioAON, 0x04, 1<<9)
	}
	mmio.Clear(gioAON, 0x08, 1<<9) // IODIR: output
}

// Uptime returns the time since the SoC came out of reset.
func Uptime() int64 { return nanotime() }

// entry is the counter at the image's first instruction (cpuinit.s),
// initialised so that it lives in .noptrdata, not in the zeroed .bss.
var entry uint64 = 1

// EntryTime returns Uptime at the moment the firmware entered the image.
func EntryTime() int64 { return int64(float64(entry) * CPU.TimerMultiplier) }
