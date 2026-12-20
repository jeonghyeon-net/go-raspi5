package hdmi

import (
	"errors"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/internal/mmio"
)

// mode is a video signal: its pixel clock in Hz and its two directions.
type mode struct {
	clock int
	h, v  timing
}

// timing is a direction's visible part, the blanking after it, in pixels or
// lines, and the polarity of its sync pulse.
type timing struct {
	active, front, sync, back int
	positive                  bool
}

func (t timing) total() int { return t.active + t.front + t.sync + t.back }

func (m mode) rate() float64 {
	return float64(m.clock) / float64(m.h.total()*m.v.total())
}

// fullHD is for monitors that do not tell their modes.
var fullHD = mode{148_500_000, timing{1920, 88, 44, 148, true}, timing{1080, 4, 5, 36, true}}

// maxClock is what HDMI can send without scrambling.
const maxClock = 340_000_000

// A transmitter's registers, 0x5000 from the other one's.
const (
	tx   = 0x70_0000
	core = tx + 0x1400
	dvp  = tx + 0x1000
	phy  = tx + 0x1d00

	txReset   = tx + 0x4
	csc       = tx + 0x100   // colour conversion, 0x80 apart
	videoCtl  = tx + 0x20044 // 4 apart
	fifoCtl   = core + 0x7c
	scheduler = core + 0xe8
	hotplug   = core + 0x1c8
	clockStop = dvp + 0xbc
	phyReset  = phy + 0x190
	rmOffset  = tx + 0x2018
)

func (p *port) tx(reg uint32) uint32 { return reg + p.n*0x5000 }

func (p *port) connected() bool { return p.w.Read(p.tx(hotplug))&1 != 0 }

// start makes the port send a picture with the timing m. It is the part of
// the work the firmware does for a monitor that is connected at start-up.
func (p *port) start(m mode) error {
	write := func(reg uint32, values ...uint32) {
		for i, v := range values {
			p.w.Write(reg+uint32(i)*4, v)
		}
	}
	w := p.w

	// clocks: transmitter, pixel bus, scaler (0: the fastest)
	p.clock(13, uint32(max(120_000_000, m.clock/100*101)))
	p.clock(9, uint32(m.clock))
	p.clock(14, uint32(max(75_000_000, min(m.clock, 300_000_000))))
	p.clock(4, 0)
	p.clock(16, 0)

	mmio.Set(w, txReset, 2<<p.n)
	time.Sleep(time.Millisecond)
	mmio.Clear(w, txReset, 2<<p.n)
	write(tx+0x20000, 0)
	mmio.Set(w, p.tx(clockStop), 2)

	// scaler: an empty list until screen sets one
	mmio.Set(w, hvsControl, 1<<31)
	end := 1024 + p.n*256 + 127
	write(lists+end*4, 1<<31)
	write(p.ch(chList), end)
	write(p.ch(chControl), 1<<30)
	write(p.ch(chControl), 1<<31|uint32(m.h.active-1)<<16|uint32(m.v.active-1))

	p.startPHY(m.clock)

	// transmitter: the timing again, 8 bits a colour, DVI (no audio)
	mmio.Set(w, p.tx(scheduler), 1<<15|1<<5)
	var polarity uint32
	if m.v.positive {
		polarity |= 1 << 15
	}
	if m.h.positive {
		polarity |= 1 << 14
	}
	verta := uint32(m.v.sync<<24 | m.v.front<<16 | m.v.active)
	write(p.tx(core+0xec), uint32(m.h.front<<16|m.h.active)|polarity, uint32(m.h.back<<16|m.h.sync))
	write(p.tx(core+0xf4), verta, uint32(m.v.back))
	write(p.tx(core+0x100), verta, uint32(m.h.total()/2<<16|m.v.back))
	write(p.tx(core+0x18c), w.Read(p.tx(core+0x18c))&^0x70f|2<<8)
	write(p.tx(core+0x198), w.Read(p.tx(core+0x198))&^0xffff|1<<4)
	mmio.Set(w, p.tx(core+0x194), 1<<31)
	mmio.Clear(w, p.tx(core+0x114), 0xf)
	write(p.tx(clockStop), 0)

	// pixel valve
	mmio.Clear(w, p.pv(pvControl), 1)
	mmio.Set(w, p.pv(pvControl), 1<<1)
	write(p.pv(pvVControl), 1<<29|1<<1, 0,
		uint32(m.h.back<<16|m.h.sync), uint32(m.h.front<<16|m.h.active),
		uint32(m.v.back<<16|m.v.sync), uint32(m.v.front<<16|m.v.active))
	write(p.pv(0x34), 8<<2)
	write(p.pv(0x94), 1<<8|1<<4|1)
	write(p.pv(pvControl), 46<<15|1<<14|1<<13|1<<12|1<<1) // ask for pixels below 46 of 64 bytes
	mmio.Set(w, p.pv(pvControl), 1)

	// colours: full range RGB as it is
	write(p.tx(dvp+0xf0), 0, 0x354021)
	write(csc+p.n*0x80+4, 0x2000, 0, 0x2000<<16, 0, 0, 0x2000)
	write(csc+p.n*0x80+0x2c, 0)
	write(csc+p.n*0x80, 1<<2|3)

	write(p.tx(fifoCtl), 1)
	mmio.Set(w, p.pv(pvVControl), 1)
	video := uint32(1<<31 | 1<<30 | 1<<29 | 1<<23 | 1<<16)
	if !m.v.positive {
		video |= 1 << 28
	}
	if !m.h.positive {
		video |= 1 << 27
	}
	write(videoCtl+p.n*4, video)
	mmio.Clear(w, p.tx(scheduler), 1)
	for range 2 {
		write(p.tx(fifoCtl), 1)
		write(p.tx(fifoCtl), 1|1<<6)
		time.Sleep(time.Millisecond)
	}
	if !mmio.Poll(w, p.tx(fifoCtl), 1<<14, 1<<14, 10*time.Millisecond) {
		return errors.New("hdmi: the transmitter does not start")
	}
	return nil
}

// startPHY makes the pixel clock and switches on the drivers of the cable.
func (p *port) startPHY(clock int) {
	write := func(reg uint32, values ...uint32) {
		for i, v := range values {
			p.w.Write(p.tx(reg)+uint32(i)*4, v)
		}
	}
	// the oscillator runs at 8 to 12 GHz, a multiple of ten bits a pixel
	lo := (8_000_000_000 + clock*10 - 1) / (clock * 10)
	hi := (12_000_000_000 - 1) / (clock * 10)
	div := lo + (hi-lo)/2

	write(phy+0x00, 0, 0)
	write(phy+0x28, 1<<4)
	write(phy+0x60, 0x810c6000, 0x00b8c451, 0x46402e31, 0x00b8c005, 0x42410261,
		0xcc021001, 0xc8301c80, 0xb0804444, 0xf80f8000)
	write(phy+0x1c, 1<<13|54) // MHz of the reference
	write(phy+0x00, 0x7f)
	write(rmOffset, 1<<31|uint32(uint64(clock)*10*uint64(div)<<21/54_000_000))
	write(phy+0x2c, 1<<10|uint32(div))
	write(phy+0x44, 0)
	write(phy+0x28, 2<<2|1)

	// currents and termination of the three colours and of the clock
	lane := uint32(8<<28 | 1<<23 | 1<<17 | 8<<12 | 7<<8)
	last := lane
	switch {
	case clock > 297_000_000:
		lane |= 1<<26 | 3<<18 | 1<<16
		last = lane | 1<<20 | 1<<11
	case clock > 222_000_000:
		lane = 12<<28 | 1<<23 | 1<<18 | 1<<17 | 1<<16
		last = lane | 1<<11
	}
	write(phy+0x08, lane, lane, lane, last)
	write(phy+0x54, 0)
	write(phy+0x04, 0x1cf)
	write(phyReset+4, 1)
	mmio.Clear(p.w, p.tx(phyReset), 1)
	mmio.Set(p.w, p.tx(phyReset), 1)
}
