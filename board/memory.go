//go:build tamago

package board

import (
	"runtime/debug"
	"unsafe"

	"github.com/usbarmory/tamago/arm64"
	"github.com/usbarmory/tamago/dma"
)

// The firmware tells how much memory the board has. Go wants one range, but the
// end of the first GiB is taken: by memory shared with devices and by the
// VideoCore. On boards with more than 1 GiB the last piece of the memory is
// mapped there instead:
//
//	addresses   0x200000 - hole   hole - 1 GiB   1 GiB - moved
//	memory      the same          moved - top    the same
//
// Devices do not snoop the CPU caches, so the memory shared with them is mapped
// uncached, at window: neither side can see stale data.
const (
	window  = 0x7f_c000_0000
	dmaSize = 16 << 20
	block   = 2 << 20 // what the MMU maps at once
	gib     = 1 << 30

	normalNC = 2 << arm64.TTE_ATTR // see initMemory
)

// Found by findMemory, before the runtime starts. The values here keep them out
// of .bss.
var (
	dmaStart uint64 = 1 // device address of the shared memory
	hole     uint64 = 1
	moved    uint64 = 1 // 0 if the board has no more than 1 GiB

	bootStack = [1024]uint64{1}
)

// The image is loaded at 0x200000 and its Go text linked at 0x210000.
//
//go:linkname ramStart runtime/goos.RamStart
var ramStart uint = 0x200000

//go:linkname ramSize runtime/goos.RamSize
var ramSize uint = 1

//go:linkname ramStackOffset runtime/goos.RamStackOffset
var ramStackOffset uint = 0x100

// findMemory asks the firmware. It is called by cpu.s before the runtime starts,
// so it must not allocate memory, and with only the first GiB mapped. It maps
// the rest that the runtime gets.
func findMemory() {
	low, top := uint64(0x3f000000), uint64(gib) // what every Pi 5 has
	if r := property(0x10005, 0, 0); r != nil { // GET_ARM_MEMORY: in the first GiB
		low = uint64(r[0] + r[1])
	}
	if r := property(0x10002, 0); r != nil && r[0]>>23&1 != 0 { // GET_BOARD_REVISION
		top = 256 << 20 << (r[0] >> 20 & 7)
	}
	dmaStart = low&^(block-1) - dmaSize
	hole = min(dmaStart, reserved)
	end := hole
	if moved = 0; top > gib {
		moved = top - (gib - hole)
		end = moved
	}
	ramSize = uint(end) - ramStart
	table := (*[512]uint64)(unsafe.Pointer(uintptr(ramStart) + 0x1000))
	for i := uint64(1); i*gib < end; i++ {
		table[i] = i*gib | arm64.MemoryAttributes | arm64.TTE_EXECUTE_NEVER | arm64.TTE_BLOCK
	}
}

func setMAIR(v uint64)

func initMemory() {
	setMAIR(0x44_ff_00) // attributes 0 and 1 as tamago's, 2: Normal uncached
	if moved != 0 {
		CPU.ConfigureMMU(hole, gib, moved, arm64.MemoryAttributes|arm64.TTE_EXECUTE_NEVER|arm64.TTE_BLOCK)
	}
	uncached(dmaStart, dmaSize)
	initLog()
}

// uncached maps memory at window.
func uncached(addr, size uint64) {
	CPU.ConfigureMMU(window+addr, window+addr+size, addr, 1<<arm64.TTE_AF|arm64.TTE_INNER_SH|
		normalNC|arm64.TTE_EXECUTE_NEVER|arm64.TTE_BLOCK)
	CPU.InvalidateDataCache(uint(window+addr), int(size))
}

func init() {
	dma.Init(uint(window+dmaStart), dmaSize)
	// rather collect garbage more often than run out of memory
	debug.SetMemoryLimit(int64(ramSize / 10 * 9))
}

// Memory returns how much memory Go can use, in bytes. It takes only what the
// program needs, when it needs it.
func Memory() uint64 { return uint64(ramSize) }

// DMA returns zeroed memory for a device, and its address. RP1's devices use
// the same addresses: the firmware maps all memory at PCIe address 0. The
// memory is never freed, drivers allocate their buffers once. DMA panics when
// the 16 MiB are used up.
func DMA(size, align int) (buf []byte, addr uint64) {
	a, buf := dma.Reserve(size, max(align, 64))
	clear(buf)
	return buf, uint64(a) - window
}

// Address returns where a device finds b, which is ordinary Go memory: the
// device must be able to use all of the board's memory, and the caches have to
// be cleaned. ok is false if b lies in two pieces.
func Address(b []byte) (addr uint64, ok bool) {
	start := uint64(uintptr(unsafe.Pointer(unsafe.SliceData(b))))
	end := start + uint64(len(b))
	switch {
	case end <= hole || start >= gib:
		return start, true
	case start >= hole && end <= gib:
		return start - hole + moved, true
	}
	return 0, false
}
