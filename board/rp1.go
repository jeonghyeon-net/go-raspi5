//go:build tamago

package board

import (
	"errors"
	"math/bits"
	"sync"
	"sync/atomic"

	"github.com/jeonghyeon-net/go-raspi5/internal/mmio"
)

// RP1 is the chip with the Pi 5's GPIO header, Ethernet and USB. It is a
// PCIe device whose registers the firmware maps, and leaves mapped with
// pciex4_reset=0 in config.txt.
const (
	pcie2     = 0x10_0012_0000
	pcie2INTA = 229 + 32
	rp1Cfg    = 0x10_8000 // PCIE_APBS: interrupt sources
	rp1Lines  = 61
)

// ErrRP1 means the firmware closed the link to RP1.
var ErrRP1 = errors.New("board: RP1 is not reachable, set pciex4_reset=0 in config.txt")

var (
	rp1Line   [rp1Lines]atomic.Pointer[Line]
	rp1Window = sync.OnceValues(openRP1)
)

func openRP1() (mmio.Mem, error) {
	if *reg(pcie2 + 0x4068)&0x30 != 0x30 { // MISC_PCIE_STATUS: link up
		return 0, ErrRP1
	}
	*reg(pcie2 + 0x18) = 1<<16 | 1<<8 // RP1 is on bus 1, the firmware cleared this
	*reg(pcie2 + 0x9000) = 1 << 20    // configuration space of bus 1, device 0
	*reg(pcie2 + 0x8004) = 6          // command: memory, bus master, INTx
	w := mmio.Mem(uintptr(*reg(pcie2 + 0x4080))<<32 | uintptr(*reg(pcie2 + 0x4070)&0xfff0)<<16)
	for i := range uint32(rp1Lines) {
		w.Write(rp1Cfg+0xc08+i*4, 1) // MSIX_CFG clear ENABLE
	}
	handle(pcie2INTA, 0, func() {
		active := uint64(w.Read(rp1Cfg+0x10c))<<32 | uint64(w.Read(rp1Cfg+0x108)) // INTSTAT
		for ; active != 0; active &= active - 1 {
			i := bits.TrailingZeros64(active)
			if l := rp1Line[i].Load(); l != nil && w.Read(rp1Cfg+8+uint32(i)*4)&1 != 0 {
				w.Write(rp1Cfg+0xc08+uint32(i)*4, 1) // off until the next Wait
				l.fire()
			}
		}
		w.Read(rp1Cfg + 8) // the writes have arrived, and the line is released
		unmask(pcie2INTA)
	})
	unmask(pcie2INTA)
	return w, nil
}

// RP1 returns the registers of the RP1 device at offset off (RP1 datasheet
// address minus 0x4000_0000).
func RP1(off uint32) (mmio.Mem, error) {
	w, err := rp1Window()
	return w + mmio.Mem(off), err
}

// RP1Line returns RP1 interrupt source n. Call it after RP1 succeeded.
func RP1Line(n int) *Line {
	w, _ := rp1Window()
	l := newLine(func() { w.Write(rp1Cfg+0x808+uint32(n)*4, 1) }) // set ENABLE
	rp1Line[n].Store(l)
	return l
}
