//go:build tamago

package board

import (
	"github.com/usbarmory/tamago/arm64"
	"github.com/usbarmory/tamago/dma"
)

// Memory shared with devices. They do not snoop the CPU caches, so it is
// mapped uncached: neither side can see stale data.
const (
	dmaStart = 0x3e000000
	dmaEnd   = 0x3f000000
)

func setMAIR(v uint64)

func initDMA() {
	setMAIR(0x44_ff_00) // attributes 0 and 1 as tamago's, 2: Normal uncached
	uncached(dmaStart, dmaEnd)
	initLog()
}

func uncached(start, end uint64) {
	const normalNC = 2 << arm64.TTE_ATTR
	CPU.ConfigureMMU(start, end, 0, 1<<arm64.TTE_AF|arm64.TTE_INNER_SH|
		normalNC|arm64.TTE_EXECUTE_NEVER|arm64.TTE_BLOCK)
	CPU.InvalidateDataCache(uint(start), int(end-start))
}

func init() { dma.Init(dmaStart, dmaEnd-dmaStart) }

// DMA returns zeroed memory for a device, and its address. RP1's devices use
// the same addresses: the firmware maps all memory at PCIe address 0. The
// memory is never freed, drivers allocate their buffers once. DMA panics when
// the 16 MiB are used up.
func DMA(size, align int) (buf []byte, addr uint64) {
	a, buf := dma.Reserve(size, max(align, 64))
	clear(buf)
	return buf, uint64(a)
}
