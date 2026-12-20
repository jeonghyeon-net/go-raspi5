package eth

import (
	"bytes"
	"fmt"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

// model is the GEM with its PHY, and a cable whose far end returns every
// frame. It finds descriptors and buffers through the addresses that alloc
// gave out, as the DMA does.
type model struct {
	mu     sync.Mutex
	regs   map[uint32]uint32
	mask   uint32
	phy    [32]uint16
	misc   uint16 // auxctl shadow 7
	shadow [32]uint16
	mem    map[uint64][]byte
	next   uint64
	rx, tx uint32 // current descriptors
	irq    chan struct{}
	lost   int
}

const partner = 0xc1e1 // a switch: 10, 100, full, half, acknowledge

func newModel() *model {
	m := &model{regs: map[uint32]uint32{}, mem: map[uint64][]byte{}, next: 0x3e000000, irq: make(chan struct{}, 1)}
	m.phy[physid1], m.phy[physid2] = phyID>>16, phyID&0xffff
	m.phy[bmsr] = 0x7949
	m.shadow[3] = 0x155
	m.shadow[0xe] = 0x31
	return m
}

// plug connects a cable to a partner with these abilities, or unplugs it.
func (m *model) plug(lpa, lpa1000 uint16) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.phy[anlpar], m.phy[gbsr] = lpa, lpa1000
	m.phy[bmsr] &^= linkUp | anegDone
	if lpa != 0 {
		m.phy[bmsr] |= linkUp | anegDone
	}
}

func (m *model) alloc(size, align int) ([]byte, uint64) {
	words := make([]uint64, (size+7)/8)
	b := unsafe.Slice((*byte)(unsafe.Pointer(&words[0])), size)
	a := m.next
	m.next += uint64(size+4095) &^ 4095
	m.mem[a] = b
	return b, a
}

func (m *model) at(addr uint32, size int) []byte {
	for a, b := range m.mem {
		if uint64(addr) >= a && uint64(addr)+uint64(size) <= a+uint64(len(b)) {
			return b[uint64(addr)-a:][:size]
		}
	}
	panic(fmt.Sprintf("DMA to %#x", addr))
}

func (m *model) desc(addr uint32) *[2]uint32 { return (*[2]uint32)(unsafe.Pointer(&m.at(addr, 8)[0])) }

func (m *model) Wait(time.Duration) bool { <-m.irq; return true }

func (m *model) raise(bits uint32) {
	m.regs[isr] |= bits & m.mask
	if m.regs[isr] != 0 {
		select {
		case m.irq <- struct{}{}:
		default:
		}
	}
}

func (m *model) Read(off uint32) uint32 {
	m.mu.Lock()
	defer m.mu.Unlock()
	v := m.regs[off]
	switch off {
	case isr:
		m.regs[isr] = 0
	case nsr:
		return mdioDue
	}
	return v
}

func (m *model) Write(off, v uint32) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch off {
	case man:
		v = m.mdio(v)
	case ier:
		m.mask |= v
	case idr:
		m.mask &^= v
	case rbqp:
		m.rx = v
	case tbqp:
		m.tx = v
	case ncr:
		start := v&txStart != 0
		v &^= txStart
		m.regs[ncr] = v
		if start && v&txEnable != 0 {
			m.transmit()
		}
	}
	m.regs[off] = v
}

func (m *model) mdio(v uint32) uint32 {
	reg, data := v>>18&31, uint16(v)
	if v>>23&31 != phyAddr {
		return v | 0xffff
	}
	if v>>28&3 == 1 {
		switch {
		case reg == auxctl && data&0x8007 == 0x8007:
			m.misc = data &^ 0x8000
		case reg == shadow && data>>15 == 1:
			m.shadow[data>>10&31] = data & 0x3ff
		}
		m.phy[reg] = data
		return v
	}
	data = m.phy[reg]
	switch {
	case reg == auxctl && data == 0x7007:
		data = m.misc | 7
	case reg == shadow && data>>15 == 0:
		data |= m.shadow[data>>10&31]
	}
	return v&^0xffff | uint32(data)
}

func (m *model) transmit() {
	for {
		d := m.desc(m.tx)
		status := atomic.LoadUint32(&d[1])
		if status&txUsed != 0 {
			return
		}
		frame := slices.Clone(m.at(d[0], int(status&0x3fff)))
		atomic.StoreUint32(&d[1], status|txUsed)
		if m.tx += 8; status&txWrap != 0 {
			m.tx = m.regs[tbqp]
		}
		m.raise(txDone)
		r := m.desc(m.rx)
		addr := atomic.LoadUint32(&r[0])
		if addr&rxUsed != 0 {
			m.lost++
			m.raise(rxNone)
			continue
		}
		copy(m.at(addr&^3, bufSize), frame)
		r[1] = uint32(len(frame)) | 3<<14
		atomic.StoreUint32(&r[0], addr|rxUsed)
		if m.rx += 8; addr&rxWrap != 0 {
			m.rx = m.regs[rbqp]
		}
		m.raise(rxDone)
	}
}

var testMAC = net.HardwareAddr{2, 0x11, 0x22, 0x33, 0x44, 0x55}

func start(t *testing.T, m *model) *Device {
	t.Helper()
	d, err := open(m, m, m.alloc, testMAC)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func awaitLink(t *testing.T, d *Device, want bool) {
	t.Helper()
	select {
	case up := <-d.Link():
		if up != want {
			t.Fatalf("link up = %v", up)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no news about the link")
	}
}

func TestLink(t *testing.T) {
	m := newModel()
	d := start(t, m)
	awaitLink(t, d, false)
	if err := d.WriteFrame(make([]byte, 60)); err == nil {
		t.Error("sent a frame without a link")
	}
	for _, tt := range []struct {
		lpa, lpa1000 uint16
		speed        int
		cfg          uint32
	}{
		{partner, 1 << 11, 1000, gigabit | fullDuplex},
		{partner, 0, 100, speed100 | fullDuplex},
		{1 << 7, 0, 100, speed100},
		{1 << 6, 0, 10, fullDuplex},
		{1 << 5, 0, 10, 0},
	} {
		m.plug(tt.lpa, tt.lpa1000)
		awaitLink(t, d, true)
		if d.Speed() != tt.speed {
			t.Errorf("%d Mbit/s, want %d", d.Speed(), tt.speed)
		}
		if got := m.Read(ncfgr) & (gigabit | speed100 | fullDuplex); got != tt.cfg {
			t.Errorf("%d Mbit/s: configuration %#x, want %#x", tt.speed, got, tt.cfg)
		}
		m.plug(0, 0)
		awaitLink(t, d, false)
	}
	if m.misc&(1<<8) == 0 || m.shadow[3] != 0x355 {
		t.Errorf("RGMII delays: misc %#x, clock %#x", m.misc, m.shadow[3])
	}
	if m.shadow[0xd] != 0xaa || m.shadow[0xe] != 0x3a || m.phy[expData] != 0x180 {
		t.Errorf("LEDs: %#x, %#x, %#x", m.shadow[0xd], m.shadow[0xe], m.phy[expData])
	}
	if m.Read(sa1b) != 0x33221102 || m.Read(sa1t) != 0x5544 {
		t.Errorf("address %#x %#x", m.Read(sa1b), m.Read(sa1t))
	}
}

func TestSpeedChange(t *testing.T) {
	m := newModel()
	m.plug(partner, 1<<11)
	d := start(t, m)
	awaitLink(t, d, true)
	m.plug(partner, 0) // moved to another switch between two looks
	awaitLink(t, d, false)
	awaitLink(t, d, true)
}

// Speed follows the link also when nobody reads the channel.
func TestNobodyListens(t *testing.T) {
	m := newModel()
	d := start(t, m)
	for i := range 6 {
		want := 0
		if i%2 == 0 {
			want = 1000
			m.plug(partner, 1<<11)
		} else {
			m.plug(0, 0)
		}
		for end := time.Now().Add(2 * time.Second); d.Speed() != want; time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("change %d: %d Mbit/s, want %d", i, d.Speed(), want)
			}
		}
	}
}

func TestFrames(t *testing.T) {
	m := newModel()
	m.plug(partner, 1<<11)
	d := start(t, m)
	awaitLink(t, d, true)
	const frames = 3 * ringSize
	go func() {
		for i := range frames {
			if err := d.WriteFrame(bytes.Repeat([]byte{byte(i)}, 60+i%1455)); err != nil {
				t.Error(err)
			}
			if i%100 == 99 {
				time.Sleep(time.Millisecond) // the reader keeps up
			}
		}
	}()
	buf := make([]byte, bufSize)
	for i := range frames {
		n, err := d.ReadFrame(buf)
		if err != nil || n != 60+i%1455 || buf[0] != byte(i) || buf[n-1] != byte(i) {
			t.Fatalf("frame %d: %d bytes of %#x, %v", i, n, buf[0], err)
		}
	}
	if m.lost != 0 {
		t.Errorf("%d frames lost", m.lost)
	}
	if err := d.WriteFrame(make([]byte, bufSize+1)); err == nil {
		t.Error("sent a frame that is too long")
	}
}

func TestNoPHY(t *testing.T) {
	m := newModel()
	m.phy[physid1] = 0xffff
	if _, err := open(m, m, m.alloc, testMAC); err == nil {
		t.Error("opened without a PHY")
	}
}
