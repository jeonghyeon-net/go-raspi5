// Package fan drives the fan on the Pi 5's fan connector, such as the Active
// Cooler.
//
//	f, err := fan.Open()
//	go f.Auto(ctx)
package fan

import (
	"context"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/internal/mmio"
)

// period is the one Linux uses, 24 kHz: no whistling.
const period = 41566 * time.Nanosecond

// Fan is the fan on the connector.
type Fan struct {
	pwm interface {
		Set(period, duty time.Duration) error
	}
	rpm  mmio.Window // the speed RP1's firmware measures
	temp func() int  // m°C
}

// Set sets the power, 0 (off) to 255 (full).
func (f *Fan) Set(level uint8) error {
	// the fan runs while the pin is low
	return f.pwm.Set(period, period*time.Duration(255-level)/255)
}

// RPM returns the speed in turns a minute, measured once a second. It is 0
// if the fan stands still or none is connected.
func (f *Fan) RPM() int { return int(f.rpm.Read(0)) }

// The steps of the Pi 5's device tree.
var (
	trips  = [...]int{50000, 60000, 67500, 75000} // m°C
	levels = [...]uint8{0, 75, 125, 175, 250}
)

const hysteresis = 5000

// step returns the step (0-4) for a temperature in m°C, coming from step s.
func step(s, temp int) int {
	for s < len(trips) && temp >= trips[s] {
		s++
	}
	for s > 0 && temp < trips[s-1]-hysteresis {
		s--
	}
	return s
}

// Auto follows the temperature of the SoC like Raspberry Pi OS until ctx
// ends: it is off below 50 °C and faster from 50, 60, 67.5 and 75 °C on. The
// fan then keeps its last speed.
func (f *Fan) Auto(ctx context.Context) error {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for s := 0; ; {
		s = step(s, f.temp())
		if err := f.Set(levels[s]); err != nil {
			return err
		}
		select {
		case <-t.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
