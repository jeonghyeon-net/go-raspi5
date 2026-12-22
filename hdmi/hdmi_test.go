package hdmi

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

// model is the display hardware: registers, a monitor with an EDID on the
// cable, and a scaler that takes a new display list at every frame.
type model struct {
	regs     map[uint32]uint32
	edid     []byte
	offset   int // in the EDID
	stopped  bool
	firmware map[uint32]uint32 // clocks
}

const bus = 0x150_8200

func (m *model) Read(off uint32) uint32 { return m.regs[off] }

func (m *model) Write(off, v uint32) {
	switch off {
	case tx + 0x1400 + 0x7c: // FIFO recentred
		v |= 1 << 14
	case pv + pvIntStat:
		v = m.regs[off] &^ v
	case bus + 0x2c:
		if v&1 != 0 {
			v |= 2 | m.transfer()
		}
	}
	m.regs[off] = v
}

func (m *model) transfer() (nack uint32) {
	if m.edid == nil || m.regs[bus]>>1 != 0x50 {
		return 4
	}
	if m.regs[bus]&1 == 0 {
		m.offset = int(m.regs[bus+4] & 0xff)
		return 0
	}
	for i := range m.regs[bus+0x24] {
		reg := bus + 0x30 + i/4*4
		m.regs[reg] = m.regs[reg]&^(0xff<<(i%4*8)) | uint32(m.edid[m.offset])<<(i%4*8)
		m.offset++
	}
	return 0
}

// Wait is the next frame.
func (m *model) Wait(time.Duration) bool {
	if m.stopped {
		return false
	}
	if m.regs[hvsVersion] == 0x54 {
		m.regs[hvs+0x11c] = m.regs[hvs+0x110]
	} else {
		m.regs[hvs+0x48] = m.regs[hvs+0x3c]
	}
	m.regs[pv+pvIntStat] |= vsync
	return true
}

// list returns the display list that is shown.
func (m *model) list(p *port) (l []uint32) {
	for a := lists + m.regs[p.ch(chActive)]*4; ; a += 4 {
		l = append(l, m.regs[a])
		if len(l) > 1 && m.regs[a] == 1<<31 {
			return l
		}
	}
}

func address(b []uint8) (uint64, bool) { return uint64(uintptr(unsafe.Pointer(&b[0]))), true }

func newModel(version uint32) (*model, *port) {
	m := &model{regs: map[uint32]uint32{hvsVersion: version, hotplug: 1}, edid: edid(), firmware: map[uint32]uint32{}}
	return m, &port{w: m, irq: m, clean: func([]uint8) {}, addr: address, clock: func(id, hz uint32) { m.firmware[id] = hz }}
}

func TestOpen(t *testing.T) {
	for _, version := range []uint32{0x53, 0x54} {
		m, p := newModel(version)
		s, err := p.open(0, 0)
		if err != nil {
			t.Fatal(err)
		}
		if s.Rect != image.Rect(0, 0, 1920, 1080) || s.Monitor.Name != "Test Monitor" || int(s.Monitor.Rate+0.5) != 60 {
			t.Errorf("got %v, %+v", s.Rect, s.Monitor)
		}
		if m.firmware[9] != 148_500_000 {
			t.Errorf("pixel clock %d", m.firmware[9])
		}

		// what Show sends is what was drawn, and stays until the next Show
		draw.Draw(s, image.Rect(5, 5, 50, 50), image.NewUniform(color.RGBA{1, 2, 3, 255}), image.Point{}, draw.Src)
		if err := s.Show(); err != nil {
			t.Fatal(err)
		}
		l := m.list(p)
		addr := uint64(l[5]&0xff)<<32 | uint64(l[6])
		if want := uint64(uintptr(unsafe.Pointer(&s.next[0]))) & (1<<40 - 1); addr != want || l[7] != uint32(s.Stride) {
			t.Errorf("the scaler reads %#x, %d bytes a line, want %#x", addr, l[7], want)
		}
		if !bytes.Equal(s.next, s.Pix) {
			t.Error("the monitor does not show the picture")
		}
		before := bytes.Clone(s.next)
		s.Set(7, 7, color.White)
		if !bytes.Equal(s.next, before) {
			t.Error("drawing changes what is shown")
		}

		// again on a running output: its mode stays
		clear(m.firmware)
		s, err = p.open(640, 480)
		if err != nil || len(m.firmware) != 0 {
			t.Errorf("open again: %v, clocks set %v", err, m.firmware)
		}
		m.stopped = true
		if err := s.Show(); err == nil {
			t.Error("Show works without frames")
		}
	}
}

func TestErrors(t *testing.T) {
	m, p := newModel(0x54)
	for _, size := range [][2]int{{8, 480}, {-640, 480}, {640, 0}, {5000, 100}} {
		if _, err := p.open(size[0], size[1]); err == nil {
			t.Errorf("%v: no error", size)
		}
	}
	m.edid = nil
	if s, err := p.open(0, 0); err != nil || s.Rect.Dx() != 1920 {
		t.Errorf("without an EDID: %v", err)
	}
	m.regs[hotplug] = 0
	if _, err := p.open(0, 0); !errors.Is(err, ErrNoMonitor) {
		t.Errorf("without a monitor: %v", err)
	}
}

func TestDisplayList(t *testing.T) {
	_, p := newModel(0x54)
	for _, tt := range []struct {
		w, h  int
		where uint32 // y, x
		size  uint32 // height, width, less one
	}{
		{1280, 720, 0, 1079<<16 | 1919},
		{640, 480, 240, 1079<<16 | 1439},
		{3840, 1080, 270 << 16, 539<<16 | 1919},
	} {
		l := p.displayList(tt.w, tt.h, 1920, 1080, 0x1_2345_6780, 0)
		if l[1] != tt.where || l[3] != tt.size || l[4] != uint32(tt.h-1)<<16|uint32(tt.w-1) {
			t.Errorf("%dx%d: at %#x, %#x from %#x", tt.w, tt.h, l[1], l[3], l[4])
		}
		if n := int(l[0] >> 24 & 63); l[n] != 1<<31 || n != len(l)-1 {
			t.Errorf("%dx%d: length %d of %d words", tt.w, tt.h, n, len(l))
		}
	}
	if l := p.displayList(1920, 1080, 1920, 1080, 0x1_2345_6780, 0); l[0]>>15&1 == 0 || len(l) != 9 {
		t.Errorf("unscaled: %x", l)
	}
}

// Memory in two pieces is no use.
func TestBuffer(t *testing.T) {
	var tried []*uint8
	p := &port{clean: func([]uint8) {}, addr: func(b []uint8) (uint64, bool) {
		tried = append(tried, &b[0])
		return 0x1_0000_0040, len(tried) == 3
	}}
	b, addr := p.buffer(100)
	if len(b) != 100 || addr != 0x1_0000_0040 || len(tried) != 3 || &b[0] != tried[2] || tried[0] == tried[1] || tried[1] == tried[2] {
		t.Errorf("%d bytes, %#x, tried %v", len(b), addr, tried)
	}
}

// Show copies the whole picture and never keeps a core for long.
func TestFlush(t *testing.T) {
	var cleaned atomic.Int64
	s := &Screen{RGBA: image.NewRGBA(image.Rect(0, 0, 1366, 768)), port: &port{clean: func(b []uint8) {
		if len(b) > 64<<10 {
			t.Errorf("%d KB at once", len(b)>>10)
		}
		cleaned.Add(int64(len(b)))
	}}}
	for i := range s.Pix {
		s.Pix[i] = uint8(i % 251)
	}
	s.back = make([]uint8, len(s.Pix))
	if s.flush(); !bytes.Equal(s.back, s.Pix) || cleaned.Load() != int64(len(s.Pix)) {
		t.Errorf("cleaned %d of %d bytes, the same picture: %v", cleaned.Load(), len(s.Pix), bytes.Equal(s.back, s.Pix))
	}
}
