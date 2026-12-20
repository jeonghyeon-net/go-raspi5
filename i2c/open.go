//go:build tamago

package i2c

import (
	"fmt"
	"sync"

	"github.com/jeonghyeon-net/go-raspi5/board"
	"github.com/jeonghyeon-net/go-raspi5/gpio"
)

var (
	mu    sync.Mutex
	buses [4]*Bus
)

// Open returns bus n with a clock of hz, 2000 to 1,000,000. The pins are
//
//	bus  SDA     SCL
//	0    GPIO 0  GPIO 1
//	1    GPIO 2  GPIO 3 (with 1.8 kΩ pull-up resistors on the board)
//	2    GPIO 4  GPIO 5
//	3    GPIO 6  GPIO 7
//
// Opening a bus again returns the same Bus and changes its clock.
func Open(n, hz int) (*Bus, error) {
	if n < 0 || n >= len(buses) {
		return nil, fmt.Errorf("i2c: no bus %d on the header", n)
	}
	mu.Lock()
	defer mu.Unlock()
	b := buses[n]
	if b == nil {
		w, err := board.RP1(0x70000 + uint32(n)*0x4000)
		if err != nil {
			return nil, fmt.Errorf("i2c: %w", err)
		}
		sda, err := gpio.Open(2 * n)
		if err != nil {
			return nil, err
		}
		scl, err := gpio.Open(2*n + 1)
		if err != nil {
			return nil, err
		}
		b = &Bus{w: w, line: board.RP1Line(7 + n), sda: sda, scl: scl}
	}
	if err := b.setSpeed(hz); err != nil {
		return nil, err
	}
	buses[n] = b
	return b, nil
}
