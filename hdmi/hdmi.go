// Package hdmi shows pictures on a monitor.
//
//	screen, err := hdmi.Open(0, 0)
//	draw.Draw(screen.RGBA, screen.Rect, image.White, image.Point{}, draw.Src)
//	screen.Show()
package hdmi

import (
	"errors"
	"fmt"
	"image"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/jeonghyeon-net/go-raspi5/internal/mmio"
)

// ErrNoMonitor means that no monitor is connected, or that it is off.
var ErrNoMonitor = errors.New("hdmi: no monitor")

// The display hardware, as offsets from the SoC's peripherals. The scaler
// (HVS) reads pictures from memory as its display lists say, a pixel valve
// (PV) gives the lines their timing and a transmitter sends them. Output n
// uses scaler channel n, pixel valve n and transmitter n.
const (
	hvs   = 0x58_0000
	lists = hvs + 0x4000 // 4096 words for display lists and filters
	pv    = 0x41_0000

	hvsVersion = hvs + 0x00 // 0x54 in BCM2712 stepping D0, 0x53 in C1
	hvsControl = hvs + 0x20

	chControl  = 0x00 // a channel's registers, see port.ch
	chControl1 = 0x04
	chList     = 0x10 // the next frame's display list
	chStatus   = 0x18
	chActive   = 0x1c // this frame's display list

	pvControl  = 0x00
	pvVControl = 0x04
	pvIntEn    = 0x24
	pvIntStat  = 0x28
	vsync      = 1 << 7 // front porch begins: the scaler takes the next list
)

// port is one of the two HDMI outputs.
type port struct {
	w     mmio.Window
	n     uint32
	irq   mmio.Waiter         // the pixel valve's
	clock func(id, hz uint32) // sets a firmware clock
	clean func(b []uint8)     // writes b from the CPU caches to memory
	addr  func(b []uint8) (addr uint64, ok bool)

	mu    sync.Mutex
	shown *Screen // keeps the memory the scaler reads
}

func (p *port) d0() bool { return p.w.Read(hvsVersion)&0xff == 0x54 }

// ch returns the address of a register of the port's scaler channel.
func (p *port) ch(reg uint32) uint32 {
	if p.d0() {
		return hvs + 0x100 + p.n*0x40 + reg
	}
	if reg >= chList { // C1 has one register less before these
		reg -= 4
	}
	return hvs + 0x30 + p.n*0x20 + reg
}

func (p *port) pv(reg uint32) uint32 { return pv + p.n*0x1000 + reg }

// running reports whether the port sends a picture: the firmware turns on a
// monitor that is connected when the board starts.
func (p *port) running() bool {
	return p.w.Read(p.ch(chControl))>>31 != 0 && p.w.Read(p.pv(pvControl))&1 != 0 && p.w.Read(p.pv(pvVControl))&1 != 0
}

// open returns the screen of the port's monitor.
func (p *port) open(width, height int) (*Screen, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.connected() {
		return nil, ErrNoMonitor
	}
	edid, err := p.readEDID()
	if err != nil {
		time.Sleep(100 * time.Millisecond) // a monitor that was just plugged in
		edid, _ = p.readEDID()
	}
	name, modes, _ := parseEDID(edid)
	if !p.running() {
		m := fullHD
		if i := slices.IndexFunc(modes, func(m mode) bool { return m.clock <= maxClock }); i >= 0 {
			m = modes[i]
		}
		if err := p.start(m); err != nil {
			return nil, err
		}
	}
	return p.screen(width, height, name)
}

// rate returns the frames per second of the mode the port runs in.
func (p *port) rate() float64 {
	div := p.w.Read(p.tx(phy+0x2c)) & 0x3ff
	clock := float64(p.w.Read(p.tx(rmOffset))&^(1<<31)) * 54e6 / (1 << 21) / 10 / float64(max(div, 1))
	total := func(reg uint32) float64 {
		a, b := p.w.Read(p.pv(reg)), p.w.Read(p.pv(reg+4))
		return float64(a>>16 + a&0xffff + b>>16 + b&0xffff)
	}
	return clock / max(total(0x0c)*total(0x14), 1)
}

// size returns the size of the mode the port runs in.
func (p *port) size() (w, h int) {
	c := p.w.Read(p.ch(chControl))
	return int(c>>16&0x1fff) + 1, int(c&0x1fff) + 1
}

// Screen is a monitor's picture, a draw.Image. Draw anywhere in it at any
// time, then call Show. The functions of image/draw are fastest with the RGBA
// field itself as the destination.
type Screen struct {
	*image.RGBA
	Monitor Monitor

	port *port
	back []uint8   // what Show copies the picture to
	next []uint8   // what the monitor shows, or will at the next frame
	list [2]uint32 // display lists that show back and next
}

func (p *port) screen(width, height int, name string) (*Screen, error) {
	w, h := p.size()
	if width == 0 && height == 0 {
		width, height = w, h
	}
	if width < 16 || height < 16 || width > 4096 || height > 4096 {
		return nil, fmt.Errorf("hdmi: no %dx%d pictures", width, height)
	}
	s := &Screen{RGBA: image.NewRGBA(image.Rect(0, 0, width, height)), port: p}
	s.Monitor = Monitor{name, w, h, p.rate()}
	var addr [2]uint64
	s.back, addr[0] = p.buffer(len(s.Pix))
	s.next, addr[1] = p.buffer(len(s.Pix))
	// 256 words for each port, after the firmware's lists; the half not in use
	base := 1024 + p.n*256 + ^p.w.Read(p.ch(chActive))&128
	s.list = [2]uint32{base, base + 32}
	for i, v := range filter {
		p.w.Write(lists+(base+64+uint32(i))*4, v)
	}
	for i, a := range addr {
		for j, v := range p.displayList(width, height, w, h, a, base+64) {
			p.w.Write(lists+(s.list[i]+uint32(j))*4, v)
		}
	}
	mmio.Set(p.w, p.ch(chControl1), 1<<8) // black around the picture
	p.w.Write(p.ch(chList), s.list[1])
	mmio.Set(p.w, p.pv(pvIntEn), vsync)
	if err := s.wait(); err != nil {
		return nil, err
	}
	p.shown = s
	return s, nil
}

// buffer returns memory for the scaler, in one piece and on cache lines of its
// own, and its address.
func (p *port) buffer(n int) ([]uint8, uint64) {
	for last := []uint8(nil); ; {
		b := make([]uint8, n+128)
		b = b[-uintptr(unsafe.Pointer(&b[0]))&63:][:n:n]
		if addr, ok := p.addr(b); ok {
			for part := range slices.Chunk(b, 32<<10) {
				p.clean(part)
			}
			return b, addr
		}
		runtime.KeepAlive(last) // the next one is elsewhere
		last = b
	}
}

// Show makes the picture visible, without tearing: it returns when the monitor
// begins a frame with it. Called in a loop, it keeps the monitor's frame rate.
func (s *Screen) Show() error {
	s.port.mu.Lock()
	defer s.port.mu.Unlock()
	if s.port.shown != s {
		return errors.New("hdmi: the output was opened again")
	}
	s.flush()
	s.back, s.next = s.next, s.back
	s.list[0], s.list[1] = s.list[1], s.list[0]
	s.port.w.Write(s.port.ch(chList), s.list[1])
	return s.wait()
}

// flush copies the picture to back, with all cores. The pieces are small, as a
// core can do nothing else in the middle of one.
func (s *Screen) flush() {
	const piece = 32 << 10
	var next atomic.Int64
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for {
				to := int(next.Add(piece))
				from := to - piece
				if from >= len(s.Pix) {
					return
				}
				b := s.back[from:min(to, len(s.Pix))]
				copy(b, s.Pix[from:])
				s.port.clean(b)
			}
		})
	}
	wg.Wait()
}

// wait waits until the scaler reads the list next is in.
func (s *Screen) wait() error {
	p := s.port
	for range 10 {
		p.w.Write(p.pv(pvIntStat), vsync)
		if p.w.Read(p.ch(chActive))&0xfff == s.list[1] {
			return nil
		}
		p.irq.Wait(100 * time.Millisecond)
	}
	return errors.New("hdmi: the output has stopped")
}

// displayList has the scaler show the picture of w x h pixels at addr as large
// as possible on a monitor of mw x mh.
func (p *port) displayList(w, h, mw, mh int, addr uint64, filter uint32) []uint32 {
	dw, dh := mw, h*mw/w
	if dh > mh {
		dw, dh = w*mh/h, mh
	}
	size := func(w, h int) uint32 { return uint32(h-1)<<16 | uint32(w-1) }

	const opaque = 0xfff << 4
	l := []uint32{
		1<<30 | 3<<13 | 7, // valid, bytes R G B A
		uint32(mh-dh)/2<<16 | uint32(mw-dw)/2,
		1<<30 | opaque,
	}
	if p.d0() {
		l[0] |= 3 << 18 // ignore A; C1 has this in the third word
		l[2] = opaque
	}
	scaled := dw != w || dh != h
	if scaled {
		l = append(l, size(dw, dh))
	}
	l = append(l, size(w, h), 0, // 0: for the scaler's own use
		// the line buffers: 2 lines in the upper half of the 1024 blocks
		(512+p.n*256)<<16|(16+p.n)<<10|uint32(addr>>32), uint32(addr), uint32(w*4))
	if scaled {
		l = append(l, p.n*512) // line memory for vertical scaling
		if 2*w < 3*dw {
			l = append(l, interpolate(w, dw), interpolate(h, dh), 0, filter, filter, filter, filter)
		} else {
			l[0] |= 3<<8 | 3<<5
			l = append(append(append(l, average(w, dw)...), average(h, dh)...), 0)
		}
	} else {
		l[0] |= 1 << 15
	}
	l[0] |= uint32(len(l)) << 24
	return append(l, 1<<31)
}

// interpolate sets one direction of the scaler's 4-tap filter: the step
// between the pixels read for two shown, and where the first one lies.
func interpolate(from, to int) uint32 {
	step := from << 16 / to
	return 1<<30 | uint32(step)<<8 | uint32(step>>11-32)&0x7f
}

// average has the scaler show the mean of the pixels it skips.
func average(from, to int) []uint32 {
	step := uint32(from << 16 / to)
	return []uint32{step << 8, 0xffffffff / step}
}

// filter has interpolate mix neighbours linearly. It is 4 taps of 8 phases
// in 9 bits each, the second half backwards.
var filter = func() (words [11]uint32) {
	tent := func(i int) uint32 { return uint32(min(255, max(0, 256-32*max(i-16, 16-i)))) }
	for i := range words {
		a, b, c := tent(3*i), tent(3*i+1), tent(3*i+2)
		switch {
		case i == 5:
			c = 0
		case i > 5:
			a, b, c = tent(3*i+1), tent(3*i), tent(3*i-1)
		}
		words[i] = a | b<<9 | c<<18
	}
	return words
}()
