// Package gpio drives the pins of the 40-pin header, by their GPIO (BCM)
// numbers.
//
//	led, err := gpio.Open(17)
//	led.Output()
//	led.Set(true)
package gpio

import (
	"fmt"
	"math/bits"
	"sync"

	"github.com/jeonghyeon-net/go-raspi5/internal/mmio"
)

// Pull is a pin's internal resistor, about 50 kΩ.
type Pull uint32

const (
	PullNone Pull = 0
	PullDown Pull = 1 << 2 // PADS: PDE
	PullUp   Pull = 1 << 3 // PADS: PUE
)

// Edge is a change of an input's level.
type Edge uint32

const (
	Falling Edge = 1 << 20 // CTRL: IRQMASK_EDGE_LOW
	Rising  Edge = 1 << 21 // CTRL: IRQMASK_EDGE_HIGH
	Both         = Falling | Rising
)

// RP1's GPIO blocks. A bank's registers are 0x4000 apart from the next
// bank's; writes at +0x2000 set and at +0x3000 clear the written bits.
const (
	ioBank = 0xd0000
	sysRIO = 0xe0000
	pads   = 0xf0000

	set, clr = 0x2000, 0x3000

	rioOut, rioOE, rioIn = 0x0, 0x4, 0x8
	pcieINTE, pcieINTS   = 0x11c, 0x124

	funcRIO  = 5
	irqMask  = 0xff << 20
	irqReset = 1 << 28
)

var bankStart = [...]int{0, 28, 34, 54}

type chip struct {
	w     mmio.Window
	lines [3]mmio.Waiter

	mu      sync.Mutex
	watched [3]bool
	events  [54]chan struct{}
}

// Pin is one GPIO. Its methods may be called from any goroutine.
type Pin struct {
	chip *chip
	bank uint32 // register offset of the bank
	n    uint32 // number in the bank
	num  int
}

func (c *chip) pin(num int) (*Pin, error) {
	for b := range 3 {
		if num >= bankStart[b] && num < bankStart[b+1] {
			return &Pin{c, uint32(b) * 0x4000, uint32(num - bankStart[b]), num}, nil
		}
	}
	return nil, fmt.Errorf("gpio: no GPIO %d", num)
}

func (p *Pin) ctrl() uint32 { return ioBank + p.bank + p.n*8 + 4 }

// Alt connects the pin to one of its other functions (0-8, RP1 datasheet,
// table 4). The bus packages call it for their pins.
func (p *Pin) Alt(function int, pull Pull) {
	pad := pads + p.bank + 4 + p.n*4
	// input enabled, output not disabled, Schmitt trigger and drive kept
	p.chip.w.Write(pad, p.chip.w.Read(pad)&^(1<<7|uint32(PullUp|PullDown))|1<<6|uint32(pull))
	p.chip.w.Write(p.ctrl(), p.chip.w.Read(p.ctrl())&irqMask|4<<5|uint32(function))
}

// Input makes the pin an input.
func (p *Pin) Input(pull Pull) {
	p.chip.w.Write(sysRIO+p.bank+rioOE+clr, 1<<p.n)
	p.Alt(funcRIO, pull)
}

// Output makes the pin an output at its last Set level.
func (p *Pin) Output() {
	p.chip.w.Write(sysRIO+p.bank+rioOE+set, 1<<p.n)
	p.Alt(funcRIO, PullNone)
}

// Set drives an output high or low.
func (p *Pin) Set(high bool) {
	alias := uint32(clr)
	if high {
		alias = set
	}
	p.chip.w.Write(sysRIO+p.bank+rioOut+alias, 1<<p.n)
}

// Get returns the level at the pin, input or output.
func (p *Pin) Get() bool { return p.chip.w.Read(sysRIO+p.bank+rioIn)>>p.n&1 != 0 }

// Watch returns a channel that receives after the pin saw edge. Edges that
// come faster than they are received are merged. An edge of 0 ends watching.
func (p *Pin) Watch(edge Edge) <-chan struct{} {
	c := p.chip
	c.mu.Lock()
	defer c.mu.Unlock()
	b := p.bank / 0x4000
	if c.events[p.num] == nil {
		c.events[p.num] = make(chan struct{}, 1)
	}
	if !c.watched[b] {
		c.watched[b] = true
		go c.serve(b)
	}
	c.w.Write(p.ctrl()+clr, irqMask)
	c.w.Write(p.ctrl()+set, irqReset|uint32(edge))
	alias := uint32(set)
	if edge == 0 {
		alias = clr
	}
	c.w.Write(ioBank+p.bank+pcieINTE+alias, 1<<p.n)
	return c.events[p.num]
}

func (c *chip) serve(b uint32) {
	for {
		c.lines[b].Wait(0)
		c.dispatch(b)
	}
}

// dispatch acknowledges the bank's edges and passes them on.
func (c *chip) dispatch(b uint32) {
	bank := ioBank + b*0x4000
	for s := c.w.Read(bank + pcieINTS); s != 0; s &= s - 1 {
		n := uint32(bits.TrailingZeros32(s))
		c.w.Write(bank+n*8+4+set, irqReset)
		c.mu.Lock()
		ch := c.events[bankStart[b]+int(n)]
		c.mu.Unlock()
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}
