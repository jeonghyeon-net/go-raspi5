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
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/usbarmory/tamago/arm64"

	"github.com/jeonghyeon-net/go-raspi5/internal/console"
	"github.com/jeonghyeon-net/go-raspi5/internal/mmio"
)

const (
	uart10 = 0x10_7d00_1000           // PL011 debug UART (9.216 MHz clock)
	gioAON = mmio.Mem(0x10_7d51_7c00) // brcmstb always-on GPIO, bank 0
	pm     = 0x10_7d20_0000           // power management, watchdog
)

// CPU is the Cortex-A76 boot core.
var CPU = &arm64.CPU{}

func reg(addr uintptr) *uint32 { return (*uint32)(unsafe.Pointer(addr)) }

func psci(fn uint64)

// text waits for the debug UART, which takes 87 µs for a character: a core that
// waited for it in the runtime's print could not be stopped for a whole line.
// The timer interrupts of preempt.go send it.
var text = console.Console{Put: send}

//go:nosplit
func send(c byte) bool {
	if *reg(uart10 + 0x18)&(1<<5) != 0 { // FR.TXFF
		return false
	}
	*reg(uart10) = uint32(c)
	return true
}

//go:linkname printk runtime/goos.Printk
//go:nosplit
func printk(c byte) {
	text.Write(c)
	logByte(c)
}

// flush waits until the last character has left the UART.
func flush() {
	text.Flush()
	for *reg(uart10 + 0x18)&(1<<3) != 0 { // FR.BUSY
	}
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
	initMemory()
	initIRQ()
	initSMP()
}

// Watchdog resets the board unless it is called again within d (at most
// 15 s); 0 stops it. The BCM2712 PM watchdog counts 65536 ticks a second.
//
//go:nosplit
func Watchdog(d time.Duration) {
	const pass = 0x5a000000
	if ending.Load() {
		return
	}
	if d == 0 {
		*reg(pm + 0x1c) = pass | 0x102 // RSTC: reset off
		return
	}
	*reg(pm + 0x24) = pass | uint32(d*65536/time.Second)&0xfffff // WDOG
	*reg(pm + 0x1c) = pass | *reg(pm + 0x1c)&^0x30 | 0x20        // RSTC: full reset
}

// PowerOff turns the board off (PSCI SYSTEM_OFF). Returning from main does
// the same.
func PowerOff() { end(0x84000008) }

// Reboot resets the board (PSCI SYSTEM_RESET).
func Reboot() { end(0x84000009) }

var ending atomic.Bool

// end leaves the rest to the secure firmware, which has the watchdog reset the board after
// 0.15 ms and waits for that on this core for ever. A call of Watchdog in that time would
// put it off: the other cores would go on until the next time the world stops, and hang.
func end(fn uint64) {
	ending.Store(true)
	flush()
	for start := nanotime(); nanotime()-start < 1e6; { // for a call that has begun
	}
	psci(fn)
}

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
