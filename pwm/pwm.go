// Package pwm makes pulses in hardware, on GPIO 12, 13, 18 and 19 and for the
// fan connector.
//
//	servo, err := pwm.Open(18)
//	servo.Set(20*time.Millisecond, 1500*time.Microsecond)
package pwm

import (
	"fmt"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/internal/mmio"
)

// RP1's PWM: four channels 0x10 apart. Writes at +0x2000 set and at +0x3000
// clear the written bits.
const (
	global    = 0x00 // bits 0-3 enable a channel
	update    = 1 << 31
	chanCtrl  = 0x14
	chanRange = 0x18
	chanPhase = 0x1c
	chanDuty  = 0x20

	trailing = 1<<8 | 1 // high for DUTY of every RANGE+1 ticks, from the start

	set, clr = 0x2000, 0x3000
)

// tick is one period of the 50 MHz crystal, which clocks the counters.
const tick = 20 * time.Nanosecond

// PWM is one channel. Use it from one goroutine at a time.
type PWM struct {
	w  mmio.Window
	ch uint32
}

// Set makes the pin high for the first duty of every period, in steps of
// 20 ns: 0 keeps it low, duty == period high. A period has 40 ns to 85 s.
// A new duty starts with the next period, a new period at once.
func (p *PWM) Set(period, duty time.Duration) error {
	n, d := period/tick, duty/tick
	if n < 2 || n >= 1<<32 || duty < 0 || duty > period {
		return fmt.Errorf("pwm: no pulse of %v every %v", duty, period)
	}
	r := p.ch * 0x10
	running := p.w.Read(global)>>p.ch&1 != 0
	if running && p.w.Read(chanRange+r) == uint32(n-1) {
		p.w.Write(chanDuty+r, uint32(d))
		return nil
	}
	p.Off()
	p.w.Write(chanCtrl+r, trailing)
	p.w.Write(chanPhase+r, 0)
	p.w.Write(chanRange+r, uint32(n-1))
	p.w.Write(chanDuty+r, uint32(d))
	p.w.Write(global+set, update|1<<p.ch)
	return nil
}

// Off stops the pulses and leaves the pin low.
func (p *PWM) Off() {
	p.w.Write(global+clr, 1<<p.ch)
	p.w.Write(global+set, update)
}
