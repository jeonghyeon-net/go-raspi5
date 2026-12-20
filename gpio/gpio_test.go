package gpio

import (
	"testing"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/internal/mmio"
)

// model is RP1's GPIO: registers with set and clear aliases, inputs that
// follow outputs or pulls, and latched edges.
type model struct {
	regs map[uint32]uint32
	in   map[uint32]uint32 // levels by bank
	lat  map[uint32]uint32 // latched edges by bank
}

func newModel() *model {
	return &model{map[uint32]uint32{}, map[uint32]uint32{}, map[uint32]uint32{}}
}

func (m *model) Read(off uint32) uint32 {
	bank := off & 0xc000
	switch off &^ 0xc000 {
	case sysRIO + rioIn:
		return m.in[bank]
	case ioBank + pcieINTS:
		return m.lat[bank] & m.regs[ioBank+bank+pcieINTE]
	}
	return m.regs[off]
}

func (m *model) Write(off, v uint32) {
	r := off &^ 0x3000
	switch off & 0x3000 {
	case set:
		v |= m.regs[r]
	case clr:
		v = m.regs[r] &^ v
	}
	bank := r & 0xc000
	if base := r &^ 0xc000; base >= ioBank && base < ioBank+0x100 && v&irqReset != 0 {
		m.lat[bank] &^= 1 << (base & 0xff / 8)
		v &^= irqReset
	}
	m.regs[r] = v
	m.update(bank)
}

func (m *model) update(bank uint32) {
	for n := range uint32(28) {
		level := m.regs[pads+bank+4+n*4]&uint32(PullUp) != 0
		if m.regs[sysRIO+bank+rioOE]>>n&1 != 0 {
			level = m.regs[sysRIO+bank+rioOut]>>n&1 != 0
		}
		old := m.in[bank]>>n&1 != 0
		if level == old {
			continue
		}
		m.in[bank] ^= 1 << n
		edge := uint32(Falling)
		if level {
			edge = uint32(Rising)
		}
		if m.regs[ioBank+bank+n*8+4]&edge != 0 {
			m.lat[bank] |= 1 << n
		}
	}
}

type never struct{}

func (never) Wait(time.Duration) bool { select {} }

func TestPins(t *testing.T) {
	c := &chip{w: newModel()}
	for _, num := range []int{0, 17, 27, 28, 33, 34, 45, 53} {
		p, err := c.pin(num)
		if err != nil {
			t.Fatal(err)
		}
		p.Input(PullUp)
		if !p.Get() {
			t.Errorf("GPIO %d pulled up reads low", num)
		}
		p.Input(PullDown)
		if p.Get() {
			t.Errorf("GPIO %d pulled down reads high", num)
		}
		p.Set(true)
		if p.Get() {
			t.Errorf("GPIO %d: Set changed an input", num)
		}
		p.Output()
		if !p.Get() {
			t.Errorf("GPIO %d output high reads low", num)
		}
		p.Set(false)
		if p.Get() {
			t.Errorf("GPIO %d output low reads high", num)
		}
	}
	for _, num := range []int{-1, 54} {
		if _, err := c.pin(num); err == nil {
			t.Errorf("GPIO %d exists", num)
		}
	}
}

func TestWatch(t *testing.T) {
	m := newModel()
	c := &chip{w: m, lines: [3]mmio.Waiter{never{}, never{}, never{}}}
	p, _ := c.pin(22)
	p.Output()
	got := func(ch <-chan struct{}) bool {
		c.dispatch(0)
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}
	for _, tt := range []struct {
		edge       Edge
		rise, fall bool
	}{{Rising, true, false}, {Falling, false, true}, {Both, true, true}, {0, false, false}} {
		ch := p.Watch(tt.edge)
		p.Set(true)
		if got(ch) != tt.rise {
			t.Errorf("edge %#x: rising seen = %v", tt.edge, !tt.rise)
		}
		p.Set(false)
		if got(ch) != tt.fall {
			t.Errorf("edge %#x: falling seen = %v", tt.edge, !tt.fall)
		}
		if got(ch) {
			t.Errorf("edge %#x: seen twice", tt.edge)
		}
	}
}
