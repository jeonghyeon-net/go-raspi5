package uart

import (
	"bytes"
	"errors"
	"io"
	"math/rand"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/internal/mmio"
)

// model is a UART whose transmitter is wired to its own receiver, with RTS on
// CTS. Both kinds of registers are in front of the same FIFOs. The wire waits
// for a full receiver, since this machine is no real-time system.
type model struct {
	mu     sync.Mutex
	irq    sync.Cond
	depth  int
	tx, rx []uint32
	regs   map[uint32]uint32
	ier    bool // interrupts are enabled
	txie   bool
	txris  bool // PL011: the FIFO drained to the level in IFLS
	flow   bool
	cut    bool // the receiver holds CTS
	away   bool // what is sent goes elsewhere
	stop   bool
}

func newModel(depth int) *model {
	m := &model{depth: depth, regs: map[uint32]uint32{}}
	m.irq.L = &m.mu
	go func() { // the wire
		for {
			m.mu.Lock()
			if m.stop {
				m.mu.Unlock()
				return
			}
			for n := rand.Intn(8); n > 0 && len(m.tx) > 0 && len(m.rx) < depth && !(m.flow && (m.cut || len(m.rx) >= depth/2)); n-- {
				if !m.away {
					m.receive(m.tx[0])
				}
				m.tx = m.tx[1:]
				m.txris = m.txris || len(m.tx) == m.level()
			}
			m.irq.Broadcast()
			m.mu.Unlock()
			time.Sleep(time.Microsecond)
		}
	}()
	return m
}

func (m *model) receive(v uint32) {
	m.rx = append(m.rx, v)
}

func (m *model) pop() (v uint32) {
	if len(m.rx) > 0 {
		v, m.rx = m.rx[0], m.rx[1:]
	}
	return v
}

func (m *model) Wait(timeout time.Duration) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for end := time.Now().Add(timeout); time.Now().Before(end); m.irq.Wait() {
		if m.ier && len(m.rx) > 0 || m.txie && m.txready() {
			return true
		}
	}
	return false
}

// level is where the PL011's transmit interrupt comes.
func (m *model) level() int { return []int{4, 8, 16, 24, 28}[m.regs[uartIFLS]&7] }

// txready is the transmit interrupt. The PL011's follows no write that leaves
// the FIFO low, the 16550's stands while the FIFO is empty.
func (m *model) txready() bool {
	if m.regs[regLCR] != 0 {
		return len(m.tx) == 0
	}
	return m.txris
}

type asPL011 struct{ *model }

func (m asPL011) Read(off uint32) (v uint32) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch off {
	case uartDR:
		return m.pop()
	case uartFR:
		if len(m.rx) == 0 {
			v |= frRXFE
		}
		if len(m.tx) == 0 {
			v |= frTXFE
		} else {
			v |= frBUSY
		}
		if len(m.tx) == m.depth {
			v |= frTXFF
		}
		return v
	case uartRIS:
		if m.txris {
			v = intTX
		}
		return v
	}
	return m.regs[off]
}

func (m asPL011) Write(off, v uint32) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.regs[off] = v
	switch off {
	case uartDR:
		if len(m.tx) == m.depth {
			panic("transmit FIFO overrun")
		}
		if m.tx = append(m.tx, v); len(m.tx) > m.level() {
			m.txris = false
		}
	case uartIMSC:
		m.ier, m.txie = v&intRX != 0, v&intTX != 0
	case uartLCRH:
		if v&(1<<4) == 0 {
			m.tx, m.rx = nil, nil
		}
	case uartCR:
		m.flow = v&(3<<14) == 3<<14
	}
}

type as16550 struct{ *model }

func (m as16550) Read(off uint32) (v uint32) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch off {
	case regDATA:
		return m.pop()
	case regLSR:
		if len(m.rx) > 0 {
			v = lsrDR | m.rx[0]&drOE>>10 | m.rx[0]&drBE>>6
		}
		if len(m.tx) == 0 {
			v |= lsrTHRE | lsrTEMT
		}
		return v
	}
	return m.regs[off]
}

func (m as16550) Write(off, v uint32) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.regs[off] = v
	switch dlab := m.regs[regLCR]&(1<<7) != 0; {
	case off == regDATA && !dlab:
		if len(m.tx) == m.depth {
			panic("transmit FIFO overrun")
		}
		m.tx = append(m.tx, v)
	case off == regIER && !dlab:
		m.ier, m.txie = v&1 != 0, v&2 != 0
	case off == regFCR:
		m.tx, m.rx = nil, nil
	case off == regMCR:
		m.flow = v&(1<<5) != 0
	}
}

// each runs a test on both kinds of UART.
func each(t *testing.T, flow bool, test func(*testing.T, *Port, *model)) {
	kinds := map[string]func(int) (*Port, *model, error){
		"PL011": func(baud int) (*Port, *model, error) {
			m := newModel(32)
			p, err := New(asPL011{m}, m, 50e6, baud, flow)
			return p, m, err
		},
		"16550": func(baud int) (*Port, *model, error) {
			m := newModel(16)
			p, err := New16550(as16550{m}, m, 96e6, baud, flow)
			return p, m, err
		},
	}
	for name, open := range kinds {
		t.Run(name, func(t *testing.T) {
			p, m, err := open(115200)
			if err != nil {
				t.Fatal(err)
			}
			test(t, p, m)
			p.Close()
			m.mu.Lock()
			m.stop = true
			m.mu.Unlock()
		})
	}
}

func TestEcho(t *testing.T) {
	each(t, false, func(t *testing.T, p *Port, _ *model) {
		sent := make([]byte, 20000)
		rand.Read(sent)
		go p.Write(sent)
		got := make([]byte, len(sent))
		if _, err := io.ReadFull(p, got); err != nil || !bytes.Equal(got, sent) {
			t.Fatalf("echo differs, error %v", err)
		}
	})
}

func TestSend(t *testing.T) {
	each(t, false, func(t *testing.T, p *Port, m *model) {
		m.mu.Lock()
		m.away = true
		m.mu.Unlock()
		for _, size := range []int{5000, 1, 17, 40, 5000} {
			start := time.Now()
			if n, err := p.Write(make([]byte, size)); n != size || err != nil {
				t.Fatalf("wrote %d of %d, %v", n, size, err)
			}
			if d := time.Since(start); d > time.Second {
				t.Fatalf("%d bytes took %v: no transmit interrupts", size, d)
			}
			p.SetBaud(115200) // waits until all is sent
		}
	})
}

func TestFlow(t *testing.T) {
	each(t, true, func(t *testing.T, p *Port, _ *model) {
		sent := make([]byte, bufSize+5000)
		rand.Read(sent)
		go p.Write(sent)
		time.Sleep(100 * time.Millisecond) // the buffer fills, the sender stops
		got := make([]byte, len(sent))
		if _, err := io.ReadFull(p, got); err != nil || !bytes.Equal(got, sent) {
			t.Fatalf("echo differs, error %v", err)
		}
	})
}

func TestOverrun(t *testing.T) {
	each(t, false, func(t *testing.T, p *Port, _ *model) {
		p.Write(make([]byte, bufSize+100))
		p.SetBaud(9600) // after all is sent
		if _, err := io.ReadFull(p, make([]byte, bufSize)); err != nil {
			t.Fatal(err)
		}
		if _, err := p.Read(make([]byte, 1)); err != ErrOverrun {
			t.Fatalf("got %v, want ErrOverrun", err)
		}
		p.Write([]byte{42})
		b := make([]byte, 9)
		if n, err := p.Read(b); n != 1 || b[0] != 42 || err != nil {
			t.Fatalf("after the overrun: %d bytes %v, %v", n, b[:n], err)
		}
	})
}

func TestFIFOOverrun(t *testing.T) {
	each(t, false, func(t *testing.T, p *Port, m *model) {
		m.mu.Lock()
		m.receive('a')
		m.receive('b' | drOE)
		m.mu.Unlock()
		b := make([]byte, 9)
		for _, want := range []struct {
			s   string
			err error
		}{{"a", nil}, {"", ErrOverrun}, {"b", nil}} {
			if n, err := p.Read(b); string(b[:n]) != want.s || err != want.err {
				t.Fatalf("got %q, %v; want %q, %v", b[:n], err, want.s, want.err)
			}
		}
	})
}

func TestBreak(t *testing.T) {
	each(t, false, func(t *testing.T, p *Port, m *model) {
		m.mu.Lock()
		m.receive(drBE)
		m.receive('x')
		m.mu.Unlock()
		b := make([]byte, 9)
		if n, err := p.Read(b); n != 1 || b[0] != 'x' || err != nil {
			t.Fatalf("got %q, %v", b[:n], err)
		}
	})
}

func TestDeadline(t *testing.T) {
	each(t, false, func(t *testing.T, p *Port, _ *model) {
		p.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
		start := time.Now()
		if _, err := p.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) || time.Since(start) > time.Second {
			t.Fatalf("got %v after %v", err, time.Since(start))
		}
		p.SetReadDeadline(time.Time{})
		time.AfterFunc(20*time.Millisecond, func() { p.Write([]byte{1}) })
		if n, err := p.Read(make([]byte, 1)); n != 1 || err != nil {
			t.Fatalf("read %d, %v", n, err)
		}
	})
}

func TestClose(t *testing.T) {
	each(t, false, func(t *testing.T, p *Port, _ *model) {
		time.AfterFunc(20*time.Millisecond, func() { p.Close() })
		if _, err := p.Read(make([]byte, 1)); !errors.Is(err, os.ErrClosed) {
			t.Errorf("Read: %v", err)
		}
		if _, err := p.Write([]byte{1}); !errors.Is(err, os.ErrClosed) {
			t.Errorf("Write: %v", err)
		}
	})
}

func TestStuckReceiver(t *testing.T) {
	each(t, true, func(t *testing.T, p *Port, m *model) {
		m.mu.Lock()
		m.cut = true
		m.mu.Unlock()
		if n, err := p.Write(make([]byte, 100)); n != m.depth || !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("wrote %d, %v", n, err)
		}
		m.mu.Lock()
		m.cut = false
		m.mu.Unlock()
	})
}

func TestDivisor(t *testing.T) {
	for _, tt := range []struct{ clock, baud, scale, want int }{
		{50e6, 115200, 64, 27<<6 | 8},
		{50e6, 3125000, 64, 1 << 6},
		{96e6, 3000000, 1, 2},
		{96e6, 115200, 1, 52},
		{50e6, 4000000, 64, 0},
		{96e6, 2400000, 1, 0},
		{96e6, 10, 1, 0},
		{96e6, 0, 1, 0},
	} {
		if d, err := divisor(tt.clock, tt.baud, tt.scale); d != tt.want || (err == nil) != (d != 0) {
			t.Errorf("divisor(%d, %d, %d) = %d, %v", tt.clock, tt.baud, tt.scale, d, err)
		}
	}
}

var _ io.ReadWriteCloser = (*Port)(nil)
var _ mmio.Window = asPL011{}
