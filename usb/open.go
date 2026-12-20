//go:build tamago

package usb

import (
	"fmt"
	"sync"

	"github.com/jeonghyeon-net/go-raspi5/board"
	"github.com/jeonghyeon-net/go-raspi5/gpio"
)

// Open starts both controllers of RP1, which have a USB 3 and a USB 2 port
// each, and returns the channel on which every device arrives, those already
// connected first.
var Open = sync.OnceValues(func() (<-chan *Device, error) {
	for _, n := range []int{42, 43} { // power switch and its overcurrent signal
		pin, err := gpio.Open(n)
		if err != nil {
			return nil, err
		}
		pin.Alt(2, gpio.PullUp)
	}
	devices := make(chan *Device)
	for i, line := range []int{31, 36} {
		w, err := board.RP1(0x200000 + uint32(i)*0x100000)
		if err != nil {
			return nil, err
		}
		c := &controller{name: fmt.Sprint(i), w: w, line: board.RP1Line(line), dma: board.DMA, devices: devices}
		if err := c.start(); err != nil {
			return nil, err
		}
	}
	return devices, nil
})
