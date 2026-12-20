//go:build tamago

package i2s

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/jeonghyeon-net/go-raspi5/board"
	"github.com/jeonghyeon-net/go-raspi5/gpio"
	"github.com/jeonghyeon-net/go-raspi5/internal/dmac"
)

var busy atomic.Bool

var prepare = sync.OnceValues(func() (hardware, error) {
	clocks, err := board.RP1(0x18000)
	if err != nil {
		return hardware{}, err
	}
	c, err := dmac.Open()
	if err != nil {
		return hardware{}, err
	}
	hw := hardware{clocks: clocks, dma: func(r dmac.Ring) (transfer, error) { return c.Start(r) }}
	hw.in, hw.inAt = blocks()
	hw.out, hw.outAt = blocks()
	return hw, nil
})

func blocks() ([]int32, uint64) {
	buf, addr := board.DMA(2*MaxBlock*8, 64)
	return unsafe.Slice((*int32)(unsafe.Pointer(&buf[0])), len(buf)/4), addr
}

// Open starts a stream of silence. There is one, as the pins are the same for
// master and slave: Close it before opening another one.
func Open(c Config) (*Stream, error) {
	hw, err := prepare()
	if err != nil {
		return nil, fmt.Errorf("i2s: %w", err)
	}
	if busy.Swap(true) {
		return nil, errors.New("i2s: already open")
	}
	function := 2 // I2S0, always master
	hw.offset, hw.rxReq, hw.txReq = 0xa0000, 0x1f, 0x20
	if c.Slave { // I2S1
		function = 4
		hw.offset, hw.rxReq, hw.txReq = 0xa4000, 0x21, 0x22
	}
	for n := 18; n <= 21; n++ {
		pin, _ := gpio.Open(n)
		pin.Alt(function, gpio.PullDown)
	}
	hw.regs, _ = board.RP1(hw.offset)
	s, err := open(c, hw)
	if err != nil {
		busy.Store(false)
		return nil, err
	}
	s.close = func() { busy.Store(false) }
	return s, nil
}
