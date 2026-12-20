package spi

import (
	"bytes"
	"errors"
	"math/rand"
	"os"
	"sync"
	"testing"
	"time"
)

// model is the controller in loopback. Like a wire, it moves frames only while
// the driver waits or looks at the FIFO levels.
type model struct {
	t      *testing.T
	regs   map[uint32]uint32
	tx, rx []uint32
	cs     bool // selected
	stuck  bool
	bytes  int // sent while selected
}

func (m *model) Set(high bool) { m.cs = !high }

func (m *model) shift(n int) {
	size := m.regs[regCTRLR0]>>16 + 1
	for ; n > 0 && len(m.tx) > 0 && m.regs[regSER] != 0 && !m.stuck; n-- {
		if !m.cs {
			m.t.Error("a frame was sent without chip select")
		}
		m.bytes += int(size / 8)
		if m.regs[regCTRLR0]&ctrlr0TxOnly == 0 {
			m.rx = append(m.rx, m.tx[0]&(1<<size-1))
		}
		m.tx = m.tx[1:]
	}
	if len(m.rx) > depth {
		m.t.Error("receive FIFO overrun")
	}
}

func (m *model) Read(off uint32) uint32 {
	switch off {
	case regDR:
		if len(m.rx) == 0 {
			m.t.Error("read from an empty FIFO")
			return 0
		}
		v := m.rx[0]
		m.rx = m.rx[1:]
		return v
	case regTXFLR:
		m.shift(rand.Intn(8))
		return uint32(len(m.tx))
	case regRXFLR:
		m.shift(rand.Intn(8))
		return uint32(len(m.rx))
	case regSR:
		m.shift(8)
		if len(m.tx) > 0 {
			return srBUSY
		}
		return srTFE
	}
	return m.regs[off]
}

func (m *model) Write(off, v uint32) {
	switch {
	case off == regDR:
		if m.tx = append(m.tx, v); len(m.tx) > depth {
			m.t.Error("transmit FIFO overrun")
		}
		return
	case off == regSSIENR && v == 0:
		if len(m.tx) > 0 && !m.stuck {
			m.t.Error("stopped before everything was sent")
		}
		m.tx, m.rx = nil, nil
	case m.regs[regSSIENR] != 0 && (off == regCTRLR0 || off == regBAUDR):
		m.t.Errorf("register %#x changed while enabled", off)
	}
	m.regs[off] = v
}

func (m *model) Wait(time.Duration) bool {
	for range 2 * depth {
		if m.regs[regIMR]&intTXE != 0 && len(m.tx) <= int(m.regs[regTXFTLR]) ||
			m.regs[regIMR]&intRXF != 0 && len(m.rx) > int(m.regs[regRXFTLR]) {
			return true
		}
		m.shift(1)
	}
	return false
}

func newBus(t *testing.T) (*bus, *model) {
	m := &model{t: t, regs: map[uint32]uint32{}}
	return &bus{w: m, line: m, pop4: func() [4]uint32 {
		return [4]uint32{m.Read(regDR), m.Read(regDR), m.Read(regDR), m.Read(regDR)}
	}}, m
}

func TestTx(t *testing.T) {
	b, m := newBus(t)
	d, err := b.device(m, 1e6, Mode3)
	if err != nil {
		t.Fatal(err)
	}
	for n := range 1200 {
		sent, got := make([]byte, n), make([]byte, n)
		rand.Read(sent)
		for _, c := range []struct{ w, r, want []byte }{
			{sent, got, sent}, {nil, got, make([]byte, n)}, {sent, nil, nil},
		} {
			rand.Read(got)
			m.bytes = 0
			if err := d.Tx(c.w, c.r); err != nil {
				t.Fatal(err)
			}
			if c.want != nil && !bytes.Equal(got, c.want) {
				t.Fatalf("%d bytes: received % x, want % x", n, got, c.want)
			}
			if m.bytes != n || m.cs {
				t.Fatalf("%d of %d bytes sent, selected: %v", m.bytes, n, m.cs)
			}
		}
	}
	if d.Tx(make([]byte, 3), make([]byte, 4)) == nil {
		t.Error("different lengths accepted")
	}
}

func TestShared(t *testing.T) {
	b, m := newBus(t)
	var wg sync.WaitGroup
	for i := range 4 {
		d, _ := b.device(m, 1e6*(i+1), Mode0)
		wg.Go(func() {
			for range 100 {
				got := make([]byte, 100)
				want := bytes.Repeat([]byte{byte(i)}, 100)
				if err := d.Tx(want, got); err != nil || !bytes.Equal(got, want) {
					t.Errorf("device %d: %v", i, err)
				}
			}
		})
	}
	wg.Wait()
}

func TestTimeout(t *testing.T) {
	b, m := newBus(t)
	d, _ := b.device(m, 50e6, Mode0)
	m.stuck = true
	if err := d.Tx(make([]byte, 999), make([]byte, 999)); !errors.Is(err, os.ErrDeadlineExceeded) || m.cs {
		t.Fatalf("%v, selected: %v", err, m.cs)
	}
	m.stuck = false
	if err := d.Tx(make([]byte, 999), make([]byte, 999)); err != nil {
		t.Fatal(err)
	}
}

func TestClock(t *testing.T) {
	b, m := newBus(t)
	for _, tt := range []struct{ hz, divider int }{
		{200e6, 2}, {100e6, 2}, {99e6, 4}, {50e6, 4}, {30e6, 8}, {1e6, 200}, {3052, 65532}, {3051, 0}, {0, 0}, {-5, 0},
	} {
		d, err := b.device(m, tt.hz, Mode0)
		if tt.divider == 0 && err == nil || tt.divider != 0 && (err != nil || d.divider != uint32(tt.divider)) {
			t.Errorf("%d Hz: %+v, %v", tt.hz, d, err)
		}
	}
	if _, err := b.device(m, 1e6, 4); err == nil {
		t.Error("mode 4 exists")
	}
}
