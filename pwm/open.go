//go:build tamago

package pwm

import (
	"fmt"

	"github.com/jeonghyeon-net/go-raspi5/board"
	"github.com/jeonghyeon-net/go-raspi5/gpio"
)

// pins lists block, channel and pin function by GPIO.
var pins = map[int]struct {
	block, ch uint32
	function  int
}{12: {0, 0, 0}, 13: {0, 1, 0}, 18: {0, 2, 3}, 19: {0, 3, 3}, 45: {1, 3, 0}}

// Open returns the PWM channel of GPIO n: 12, 13, 18 or 19 on the header, or
// 45, the fan connector (see package fan). The pin is low until Set.
func Open(n int) (*PWM, error) {
	at, ok := pins[n]
	if !ok {
		return nil, fmt.Errorf("pwm: GPIO %d has no PWM", n)
	}
	pin, err := gpio.Open(n)
	if err != nil {
		return nil, fmt.Errorf("pwm: %w", err)
	}
	clock, _ := board.RP1(0x18074 + at.block*0x10)
	clock.Write(4, 1)          // DIV_INT: crystal / 1
	clock.Write(0, 1<<11|2<<5) // CTRL: enable, AUXSRC crystal
	w, _ := board.RP1(0x98000 + at.block*0x4000)
	p := &PWM{w, at.ch}
	p.Off()
	pin.Alt(at.function, gpio.PullNone)
	return p, nil
}
