//go:build tamago

package hdmi

import (
	"fmt"
	"sync"
	"unsafe"

	"github.com/jeonghyeon-net/go-raspi5/board"
	"github.com/jeonghyeon-net/go-raspi5/internal/mmio"
)

// Ports is the number of HDMI outputs.
const Ports = 2

// Open returns the screen of the monitor on the first output that has one.
// The picture has the given size in pixels; the hardware scales it to the
// monitor. 0, 0 is the monitor's own size.
func Open(width, height int) (*Screen, error) {
	for n := range Ports {
		if s, err := OpenPort(n, width, height); err != ErrNoMonitor {
			return s, err
		}
	}
	return nil, ErrNoMonitor
}

// OpenPort is Open for one output: 0 is the one next to the USB-C power
// connector.
func OpenPort(n, width, height int) (*Screen, error) {
	if n < 0 || n >= Ports {
		return nil, fmt.Errorf("hdmi: no output %d", n)
	}
	return ports()[n].open(width, height)
}

var ports = sync.OnceValue(func() [Ports]*port { return [Ports]*port{newPort(0, 101), newPort(1, 110)} })

func newPort(n, irq int) *port {
	return &port{
		w:     mmio.Mem(0x10_7c00_0000),
		n:     uint32(n),
		irq:   board.SPI(irq),
		clock: setClock,
		clean: func(b []uint8) { board.CPU.CleanDataCache(uint(uintptr(unsafe.Pointer(&b[0]))), len(b)) },
		addr:  board.Address,
	}
}

// setClock switches a firmware clock on at hz, or at its maximum.
func setClock(id, hz uint32) {
	if r := board.Firmware(0x30004, id, 0); hz == 0 && len(r) == 2 { // GET_MAX_CLOCK_RATE
		hz = r[1]
	}
	board.Firmware(0x38001, id, 1)     // SET_CLOCK_STATE
	board.Firmware(0x38002, id, hz, 0) // SET_CLOCK_RATE
}
