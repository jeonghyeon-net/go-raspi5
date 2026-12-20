//go:build tamago

package fan

import (
	"fmt"

	"github.com/jeonghyeon-net/go-raspi5/board"
	"github.com/jeonghyeon-net/go-raspi5/pwm"
)

// Open returns the fan. It also succeeds without one: see RPM.
func Open() (*Fan, error) {
	p, err := pwm.Open(45)
	if err != nil {
		return nil, fmt.Errorf("fan: %w", err)
	}
	rpm, _ := board.RP1(0x9c03c) // PWM1 CHAN2_PHASE, unused by channel 2
	return &Fan{p, rpm, board.Temperature}, nil
}
