package i2c

import (
	"bytes"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/gpio"
)

// model is the controller and a 256-byte EEPROM at each address in devices.
type model struct {
	t       *testing.T
	regs    map[uint32]uint32
	devices map[uint16]*[256]byte
	tx      []uint32
	rx      []byte
	raw     uint32
	ptr     byte
	started bool
	moved   bool // the first byte written after a start is the pointer
	starts  int
	refuse  int // data bytes until one is not acknowledged, 0: never

	// the pins
	function [2]int
	driven   [2]bool // low, by us
	stuckFor int     // clock pulses until the device releases SDA
	stopped  bool    // the last change was a stop condition
}

func (m *model) abort(source uint32) {
	m.raw |= intTXABRT | intSTOP
	m.regs[regABRTSOURCE] = source
	m.tx, m.started = nil, false
}

// run executes one command.
func (m *model) run() {
	if len(m.tx) == 0 || m.stuckFor > 0 {
		return
	}
	cmd := m.tx[0]
	tar := m.regs[regTAR]
	dev := m.devices[uint16(tar&0x3ff)]
	if tar>>12&1 != m.regs[regCON]>>4&1 {
		m.t.Error("10-bit mode set in one register only")
	}
	if !m.started || cmd&cmdRESTART != 0 {
		m.started, m.moved = true, false
		m.starts++
		if dev == nil {
			m.abort(1)
			return
		}
	}
	m.tx = m.tx[1:]
	switch {
	case tar&(1<<16|1<<11) != 0: // quick command
	case cmd&cmdREAD != 0:
		m.rx = append(m.rx, dev[m.ptr])
		m.ptr++
		if len(m.rx) > 32 {
			m.t.Error("receive FIFO overrun")
		}
	case !m.moved:
		m.ptr, m.moved = byte(cmd), true
	default:
		if m.refuse > 0 {
			if m.refuse--; m.refuse == 0 {
				m.abort(1 << 3)
				return
			}
		}
		dev[m.ptr] = byte(cmd)
		m.ptr++
	}
	if cmd&cmdSTOP != 0 {
		m.raw |= intSTOP
		m.started = false
	}
}

func (m *model) Read(off uint32) uint32 {
	switch off {
	case regDATACMD:
		if len(m.rx) == 0 {
			m.t.Error("read from an empty FIFO")
			return 0
		}
		v := m.rx[0]
		m.rx = m.rx[1:]
		return uint32(v)
	case regTXFLR:
		return uint32(len(m.tx))
	case regRXFLR:
		return uint32(len(m.rx))
	case regINTR:
		m.run()
		return m.raw
	case regCLRINTR:
		m.raw = 0
	case regSTATUS, regENABLESTATUS:
		return 0
	}
	return m.regs[off]
}

func (m *model) Write(off, v uint32) {
	switch off {
	case regDATACMD:
		if m.tx = append(m.tx, v); len(m.tx) > 32 {
			m.t.Error("transmit FIFO overrun")
		}
		return
	case regENABLE:
		if v == 0 {
			m.tx, m.rx, m.started = nil, nil, false
		}
	case regCON, regTAR, regHCNT, regLCNT:
		if m.regs[regENABLE] != 0 {
			m.t.Errorf("register %#x changed while enabled", off)
		}
	}
	m.regs[off] = v
}

func (m *model) Wait(time.Duration) bool {
	for range 100 {
		pending := m.raw
		if len(m.rx) > int(m.regs[regRXTL]) {
			pending |= intRXFULL
		}
		if len(m.tx) <= int(m.regs[regTXTL]) {
			pending |= intTXEMPTY
		}
		if pending&m.regs[regINTRMASK] != 0 {
			return true
		}
		m.run()
	}
	return false
}

// modelPin is SDA (0) or SCL (1), seen through the GPIO block.
type modelPin struct {
	m *model
	n int
}

func (p modelPin) Alt(function int, pull gpio.Pull) {
	if pull != gpio.PullUp {
		p.m.t.Error("no pull-up")
	}
	p.m.function[p.n] = function
}
func (p modelPin) Input(gpio.Pull) { p.m.function[p.n] = 5; p.drive(false) }
func (p modelPin) Output()         { p.m.function[p.n] = 5; p.drive(true) }
func (p modelPin) Set(high bool) {
	if high {
		p.m.t.Error("an open-drain pin was driven high")
	}
}

func (p modelPin) Get() bool {
	return !p.m.driven[p.n] && !(p.n == 0 && p.m.stuckFor > 0)
}

func (p modelPin) drive(low bool) {
	m, sda, scl := p.m, modelPin{p.m, 0}, modelPin{p.m, 1}
	before, clock := sda.Get(), scl.Get()
	m.driven[p.n] = low
	if p.n == 1 && clock && low && m.stuckFor > 0 {
		m.stuckFor--
	}
	m.stopped = p.n == 0 && scl.Get() && !before && sda.Get()
}

func newBus(t *testing.T) (*Bus, *model) {
	m := &model{t: t, regs: map[uint32]uint32{}, devices: map[uint16]*[256]byte{0x50: {}, 0x250: {}}}
	b := &Bus{w: m, line: m, sda: modelPin{m, 0}, scl: modelPin{m, 1}}
	if err := b.setSpeed(400_000); err != nil {
		t.Fatal(err)
	}
	return b, m
}

func TestTx(t *testing.T) {
	b, m := newBus(t)
	for _, addr := range []uint16{0x50, 0x250} {
		for n := 1; n < 200; n++ {
			out := make([]byte, n+1)
			for i := range out {
				out[i] = byte(i * n)
			}
			out[0] = 7 // the place in the EEPROM
			if err := b.Tx(addr, out, nil); err != nil {
				t.Fatal(err)
			}
			in := make([]byte, n)
			m.starts = 0
			if err := b.Tx(addr, []byte{7}, in); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(in, out[1:]) || m.starts != 2 {
				t.Fatalf("%d bytes, %d starts: % x, want % x", n, m.starts, in, out[1:])
			}
		}
		in := make([]byte, 3) // goes on where the last read stopped
		if err := b.Tx(addr, nil, in); err != nil || !bytes.Equal(in, m.devices[addr][206:209]) {
			t.Fatalf("read only: % x, %v", in, err)
		}
	}
}

func TestScan(t *testing.T) {
	b, m := newBus(t)
	m.ptr = 9
	for addr := uint16(0); addr < 0x400; addr++ {
		err := b.Tx(addr, nil, nil)
		if there := m.devices[addr] != nil; there && err != nil || !there && !errors.Is(err, ErrNACK) {
			t.Errorf("address %#x: %v", addr, err)
		}
	}
	if m.ptr != 9 {
		t.Error("the scan wrote to a device")
	}
	if err := b.Tx(0x400, nil, nil); err == nil || errors.Is(err, ErrNACK) {
		t.Errorf("address 0x400: %v", err)
	}
}

func TestRefused(t *testing.T) {
	b, m := newBus(t)
	m.refuse = 3
	if err := b.Tx(0x50, make([]byte, 100), nil); !errors.Is(err, ErrNACK) {
		t.Fatal(err)
	}
	if err := b.Tx(0x50, make([]byte, 100), nil); err != nil {
		t.Fatal(err)
	}
}

func TestRecovery(t *testing.T) {
	b, m := newBus(t)
	for pulses := 1; pulses <= 9; pulses++ {
		m.stuckFor, m.stopped = pulses, false
		if err := b.Tx(0x50, []byte{1}, nil); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatal(err)
		}
		if m.stuckFor != 0 || !m.stopped || m.function != [2]int{3, 3} {
			t.Errorf("%d pulses: %d left, stop condition %v, pin functions %v", pulses, m.stuckFor, m.stopped, m.function)
		}
		if err := b.Tx(0x50, []byte{1}, nil); err != nil {
			t.Error(err)
		}
	}
}

func TestGoroutines(t *testing.T) {
	b, _ := newBus(t)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			at, in := byte(i*30), make([]byte, 20)
			out := append([]byte{at}, bytes.Repeat([]byte{byte(i + 1)}, 20)...)
			for range 50 {
				if b.Tx(0x50, out, nil) != nil || b.Tx(0x50, []byte{at}, in) != nil || !bytes.Equal(in, out[1:]) {
					t.Errorf("goroutine %d: % x", i, in)
				}
			}
		})
	}
	wg.Wait()
}

func TestSpeed(t *testing.T) {
	b, m := newBus(t)
	// shortest SCL low and high time of each mode, in ns
	for _, tt := range []struct{ hz, low, high int }{{2000, 4700, 4000}, {100e3, 4700, 4000}, {400e3, 1300, 600}, {1e6, 500, 260}} {
		if err := b.setSpeed(tt.hz); err != nil {
			t.Fatal(err)
		}
		low := (int(m.regs[regLCNT]) + 1) * 5
		high := (int(m.regs[regHCNT]) + int(m.regs[regSPKLEN]) + 7) * 5
		if low < tt.low || high < tt.high || 1e9/(low+high) > tt.hz || m.regs[regLCNT] > 0xffff {
			t.Errorf("%d Hz: SCL low %d ns, high %d ns", tt.hz, low, high)
		}
	}
	if b.setSpeed(0) == nil || b.setSpeed(2e6) == nil {
		t.Error("impossible speed accepted")
	}
}
