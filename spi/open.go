//go:build tamago

package spi

import (
	"fmt"
	"sync"

	"github.com/jeonghyeon-net/go-raspi5/board"
	"github.com/jeonghyeon-net/go-raspi5/gpio"
)

// ports are the controllers that are on the header: MISO, MOSI and SCK are 3
// pins from pin on.
var ports = map[int]struct {
	base          uint32
	irq           int
	pin, function int
	selects       []int
}{
	0: {0x50000, 19, 9, 0, []int{8, 7}},
	1: {0x54000, 20, 19, 0, []int{18, 17, 16}},
	2: {0x58000, 21, 1, 8, []int{0, 24}},
	3: {0x5c000, 22, 5, 8, []int{4, 25}},
	5: {0x64000, 24, 13, 8, []int{12, 26}},
}

var (
	mu    sync.Mutex
	buses = map[int]*bus{}
)

// Open returns the device at a chip select of bus n, for a clock of at most
// hz. The pins are
//
//	bus  MISO     MOSI     SCK      chip select 0, 1, 2
//	0    GPIO 9   GPIO 10  GPIO 11  GPIO 8, 7
//	1    GPIO 19  GPIO 20  GPIO 21  GPIO 18, 17, 16
//	2    GPIO 1   GPIO 2   GPIO 3   GPIO 0, 24
//	3    GPIO 5   GPIO 6   GPIO 7   GPIO 4, 25
//	5    GPIO 13  GPIO 14  GPIO 15  GPIO 12, 26
func Open(n, chipSelect, hz int, mode Mode) (*Device, error) {
	p, ok := ports[n]
	if !ok {
		return nil, fmt.Errorf("spi: no bus %d on the header", n)
	}
	if chipSelect < 0 || chipSelect >= len(p.selects) {
		return nil, fmt.Errorf("spi: no chip select %d on bus %d", chipSelect, n)
	}
	cs, err := gpio.Open(p.selects[chipSelect])
	if err != nil {
		return nil, err
	}
	mu.Lock()
	defer mu.Unlock()
	b := buses[n]
	if b == nil {
		w, err := board.RP1(p.base)
		if err != nil {
			return nil, fmt.Errorf("spi: %w", err)
		}
		b = &bus{w: w, line: board.RP1Line(p.irq), pop4: func() [4]uint32 {
			x, y := load4(uintptr(w) + regDR)
			return [4]uint32{uint32(x), uint32(x >> 32), uint32(y), uint32(y >> 32)}
		}}
		buses[n] = b
	}
	d, err := b.device(cs, hz, mode)
	if err != nil {
		return nil, err
	}
	cs.Set(true)
	cs.Output()
	for i := range 3 {
		pin, err := gpio.Open(p.pin + i)
		if err != nil {
			return nil, err
		}
		pin.Alt(p.function, gpio.PullNone)
	}
	return d, nil
}

// load4 reads 4 frames with one 16-byte access.
func load4(addr uintptr) (a, b uint64)
