package pwm

import (
	"testing"
	"time"
)

// model is the PWM block: a channel takes its control, range and enable bit
// at a settings update, and its duty with the next period.
type model struct {
	regs    map[uint32]uint32
	enabled uint32
	started int // periods cut short by a restart
}

func (m *model) Read(off uint32) uint32 { return m.regs[off] }

func (m *model) Write(off, v uint32) {
	r := off &^ 0x3000
	switch off & 0x3000 {
	case set:
		v |= m.regs[r]
	case clr:
		v = m.regs[r] &^ v
	}
	if r == global && v&update != 0 {
		v &^= update
		if v&^m.enabled != 0 {
			m.started++
		}
		m.enabled = v
	}
	m.regs[r] = v
}

// wave returns a channel's period and high time.
func (m *model) wave(ch uint32) (period, high time.Duration) {
	r := ch * 0x10
	if m.enabled>>ch&1 == 0 || m.regs[chanCtrl+r]&7 != 1 {
		return 0, 0
	}
	return time.Duration(m.regs[chanRange+r]+1) * tick, time.Duration(m.regs[chanDuty+r]) * tick
}

func TestSet(t *testing.T) {
	m := &model{regs: map[uint32]uint32{}}
	servo, other := &PWM{m, 2}, &PWM{m, 0}
	for _, tt := range []struct {
		period, duty time.Duration
		starts       int
	}{
		{20 * time.Millisecond, 1500 * time.Microsecond, 1},
		{20 * time.Millisecond, 2 * time.Millisecond, 1}, // no glitch
		{time.Millisecond, 0, 2},
		{time.Millisecond, time.Millisecond, 2},
		{85 * time.Second, time.Second, 3},
		{2 * tick, tick, 4},
	} {
		if err := servo.Set(tt.period, tt.duty); err != nil {
			t.Error(err)
		}
		if p, h := m.wave(2); p != tt.period || h != tt.duty || m.started != tt.starts {
			t.Errorf("Set(%v, %v) gives %v every %v, %d starts", tt.period, tt.duty, h, p, m.started)
		}
	}
	if err := other.Set(time.Second, time.Millisecond); err != nil {
		t.Error(err)
	}
	servo.Off()
	if p, _ := m.wave(2); p != 0 {
		t.Error("Off does not stop the channel")
	}
	if p, _ := m.wave(0); p != time.Second {
		t.Error("Off stops another channel")
	}
	for _, bad := range [][2]time.Duration{{0, 0}, {tick, 0}, {time.Millisecond, 2 * time.Millisecond}, {time.Second, -1}, {86 * time.Second, 0}} {
		if servo.Set(bad[0], bad[1]) == nil {
			t.Errorf("Set(%v, %v) succeeds", bad[0], bad[1])
		}
	}
}
