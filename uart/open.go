//go:build tamago

package uart

import (
	"fmt"

	"github.com/jeonghyeon-net/go-raspi5/board"
	"github.com/jeonghyeon-net/go-raspi5/gpio"
	"github.com/jeonghyeon-net/go-raspi5/internal/mmio"
)

const (
	clockHz   = 50_000_000 // RP1's crystal
	clocks    = 0x18000
	clkUART   = clocks + 0x54 // control, then the divider
	clkEnable = 1 << 11
	clkXOSC   = 2 << 5
)

// ports are the first pin of each port (TX, RX, CTS, RTS), its function and
// its interrupt.
var ports = [...]struct{ pin, function, irq int }{
	{14, 4, 25}, {0, 2, 42}, {4, 2, 43}, {8, 2, 44}, {12, 2, 45},
}

// Open returns serial port n. Its pins on the header are
//
//	port  TX       RX       CTS      RTS
//	0     GPIO 14  GPIO 15  GPIO 16  GPIO 17
//	1     GPIO 0   GPIO 1   GPIO 2   GPIO 3
//	2     GPIO 4   GPIO 5   GPIO 6   GPIO 7
//	3     GPIO 8   GPIO 9   GPIO 10  GPIO 11
//	4     GPIO 12  GPIO 13  GPIO 14  GPIO 15
//
// CTS and RTS are used only by OpenFlow. The highest speed is 3,125,000 baud.
// Close a port before opening it again.
//
// Without flow control a byte is lost, and Read returns ErrOverrun, if the
// FIFO is not emptied in time: in 2.4 ms at 115200 baud, 0.3 ms at 921600 and
// 0.09 ms at 3,000,000. On a Pi 5 that took 0.01 ms, at worst 0.2 ms with all
// cores busy and 0.6 ms with the garbage collector running all the time. Use
// OpenFlow for high speeds in such programs.
func Open(n, baud int) (*Port, error) { return open(n, baud, false) }

// OpenFlow is Open with hardware flow control: neither side sends while the
// other one is not ready.
func OpenFlow(n, baud int) (*Port, error) { return open(n, baud, true) }

func open(n, baud int, flow bool) (*Port, error) {
	if n < 0 || n >= len(ports) {
		return nil, fmt.Errorf("uart: no port %d", n)
	}
	w, err := board.RP1(0)
	if err != nil {
		return nil, fmt.Errorf("uart: %w", err)
	}
	if w.Read(clkUART)&clkEnable == 0 { // shared by all ports
		w.Write(clkUART+4, 1)
		w.Write(clkUART, clkEnable|clkXOSC)
	}
	c := ports[n]
	pulls := []gpio.Pull{gpio.PullNone, gpio.PullUp, gpio.PullUp, gpio.PullNone}
	if !flow {
		pulls = pulls[:2]
	}
	for i, pull := range pulls { // first, an unconnected RX reads as a break
		pin, err := gpio.Open(c.pin + i)
		if err != nil {
			return nil, err
		}
		pin.Alt(c.function, pull)
	}
	return New(w+mmio.Mem(0x30000+n*0x4000), board.RP1Line(c.irq), clockHz, baud, flow)
}
