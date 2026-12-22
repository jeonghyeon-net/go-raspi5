package sdhci

import (
	"bytes"
	"encoding/binary"
	"errors"
	"sync"
	"testing"
	"time"
)

// model is the controller with a card that stores blocks: command 18 reads
// and 25 writes them, 12 answers with busy, 3 without, 2 with 128 bits, and
// 19 tunes. Other commands have no answer.
type model struct {
	mu         sync.Mutex
	regs       map[uint32]uint32
	dma        []byte // at address 0x1000
	card       [1 << 20]byte
	late       time.Duration // the end of transfers
	interrupts int
	irq        bool      // the card's SDIO interrupt
	tunes      int       // tuning blocks until success
	tuned      time.Time // when the result of the last one shows
	err        uint32
	sent       []uint32 // command register values
}

const base = 0x1000

func (m *model) alloc(size, align int) ([]byte, uint64) {
	for len(m.dma)%align != 0 {
		m.dma = append(m.dma, 0)
	}
	off := len(m.dma)
	m.dma = m.dma[:off+size]
	return m.dma[off:], uint64(base + off)
}

func (m *model) Read(off uint32) uint32 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.read(off)
}

func (m *model) read(off uint32) uint32 {
	v := m.regs[off]
	switch off {
	case capsReg:
		return 200 << 8
	case clock:
		return v | v&1<<1
	case control2:
		if m.tunes == 0 && v&tuning != 0 && time.Now().After(m.tuned) {
			v = v&^tuning | tuned
			m.regs[off] = v
		}
	case status:
		if m.irq && m.regs[statusEn]&cardInt != 0 {
			v |= cardInt
		}
	}
	return v
}

func (m *model) Write(off, v uint32) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch off {
	case clock:
		if v&resetAll != 0 {
			clear(m.regs)
			v = 0
		}
		v &^= resetCmd | resetData
	case status:
		v = m.regs[status] &^ v
	}
	m.regs[off] = v
	if off == command {
		m.sent = append(m.sent, v)
		m.command(v>>24, v)
	}
}

func (m *model) command(index, v uint32) {
	st := uint32(cmdDone)
	switch index {
	case 2:
		m.regs[response], m.regs[response+12] = 0x44332211, 0x00ffeedd
	case 3:
	case 12:
		st |= dataDone
	case 18, 25:
		if m.late > 0 {
			time.AfterFunc(m.late, func() {
				m.mu.Lock()
				defer m.mu.Unlock()
				m.regs[status] |= dataDone
			})
		} else {
			st |= dataDone | m.err
		}
		m.copy(m.card[m.regs[argument]:], index == 18)
	case 19:
		st = readReady
		if m.tunes--; m.tunes == 0 {
			m.tuned = time.Now().Add(200 * time.Microsecond)
		}
	default:
		st = noResponse
	}
	m.regs[status] |= st & m.regs[statusEn]
}

func (m *model) copy(card []byte, read bool) {
	left := int(m.regs[blocks]>>16) * int(m.regs[blocks]&0xfff)
	for d := m.dma[m.regs[admaAddr]-base:]; ; d = d[8:] {
		attr, addr := binary.LittleEndian.Uint32(d), binary.LittleEndian.Uint32(d[4:])
		n := int(attr >> 16)
		if n == 0 {
			n = 1 << 16
		}
		mem := m.dma[addr-base:][:n]
		if read {
			copy(mem, card)
		} else {
			copy(card, mem)
		}
		card, left = card[n:], left-n
		m.regs[admaAddr] += 8
		if attr&2 != 0 {
			break
		}
	}
	if left != 0 {
		panic("descriptors and block count differ")
	}
}

// Wait is the interrupt line.
func (m *model) Wait(time.Duration) bool {
	for {
		m.mu.Lock()
		pending := m.read(status)&m.regs[signalEn] != 0
		if pending {
			m.interrupts++
		}
		m.mu.Unlock()
		if pending {
			return true
		}
		time.Sleep(10 * time.Microsecond)
	}
}

func newHost(t *testing.T) (*Host, *model) {
	m := &model{regs: map[uint32]uint32{}, dma: make([]byte, 0, 1<<20)}
	h, err := New(m, m, m.alloc, 256<<10)
	if err != nil {
		t.Fatal(err)
	}
	return h, m
}

func TestClock(t *testing.T) {
	h, m := newHost(t)
	for hz, want := range map[int]uint32{
		400e3: 250, 25e6: 4, 50e6: 2, 100e6: 1, 200e6: 0, 208e6: 0, 100e3: 1000, 60e6: 2,
	} {
		if err := h.SetClock(hz); err != nil {
			t.Fatal(err)
		}
		v := m.Read(clock)
		if div := v>>8&0xff | v>>6&3<<8; div != want || v&5 != 5 {
			t.Errorf("%d Hz: clock register %#x, divisor %d, want %d", hz, v, div, want)
		}
	}
	if h.SetClock(0); m.Read(clock)&5 != 0 {
		t.Error("the clock did not stop")
	}
}

func TestCommand(t *testing.T) {
	h, m := newHost(t)
	if r, err := h.Command(2, 0, R2); err != nil || r != [4]uint32{0x33221100, 0x44, 0, 0xffeedd00} {
		t.Errorf("CMD2: %#x, %v", r, err)
	}
	if _, err := h.Command(12, 0, R1b); err != nil {
		t.Error(err)
	}
	if _, err := h.Command(8, 0, R1); !errors.Is(err, ErrNoResponse) {
		t.Errorf("CMD8 without an answer: %v", err)
	}
	if _, err := h.Command(3, 0, R1); err != nil {
		t.Errorf("the command after an error: %v", err)
	}
	if m.Read(signalEn) != 0 {
		t.Error("interrupts stayed on")
	}
}

func TestTransfer(t *testing.T) {
	h, m := newHost(t)
	in, out := make([]byte, 256<<10), make([]byte, 256<<10)
	for i := range in {
		in[i] = byte(i * i >> 8)
	}
	for _, n := range []int{512, 1024, 64 << 10, 64<<10 + 512, 256 << 10} {
		if _, err := h.Transfer(25, 512, R1, 512, in[:n], true); err != nil {
			t.Fatal(err)
		}
		clear(out)
		if _, err := h.Transfer(18, 512, R1, 512, out[:n], false); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(in[:n], out[:n]) {
			t.Errorf("%d bytes came back different", n)
		}
	}
	m.interrupts = 0
	if _, err := h.Transfer(18, 0, R1, 64, out[:128], false); err != nil || m.interrupts != 0 {
		t.Errorf("%d interrupts for a short transfer, %v", m.interrupts, err)
	}
	m.late = time.Millisecond
	start := time.Now()
	for _, n := range []int{128, 4096} {
		if _, err := h.Transfer(18, 0, R1, 64, out[:n], false); err != nil {
			t.Error(err)
		}
	}
	if d := time.Since(start); d < 2*m.late || d > 500*time.Millisecond {
		t.Errorf("waited %v for a slow card", d)
	}
	m.late = 0
	m.err = 1 << 21 // checksum
	if _, err := h.Transfer(18, 0, R1, 512, out[:512], false); err == nil {
		t.Error("a data error was not reported")
	}
	for _, n := range []int{0, 100, 256<<10 + 512} {
		if _, err := h.Transfer(18, 0, R1, 512, make([]byte, n), false); err == nil {
			t.Errorf("%d bytes accepted", n)
		}
	}
}

func TestTune(t *testing.T) {
	h, m := newHost(t)
	h.SetTiming(SDR104)
	start := time.Now()
	if m.tunes = 40; h.Tune(19) != nil || m.Read(control2) != uint32(SDR104)<<16|tuned {
		t.Errorf("tuning failed, control 2 is %#x", m.Read(control2))
	}
	if d := time.Since(start); d > 30*time.Millisecond {
		t.Errorf("tuning took %v", d)
	}
	if m.tunes = 90; h.Tune(19) != nil { // 64 blocks are not enough
		t.Error("tuning did not try again")
	}
	if m.tunes = 200; h.Tune(19) == nil || m.Read(control2) != uint32(SDR104)<<16 {
		t.Errorf("endless tuning worked, control 2 is %#x", m.Read(control2))
	}
}

func TestCardInterrupt(t *testing.T) {
	h, m := newHost(t)
	if h.WaitCard(time.Millisecond) {
		t.Error("an interrupt without a cause")
	}
	for range 100 { // together with transfers
		got := make(chan bool)
		go func() { got <- h.WaitCard(10 * time.Second) }()
		if _, err := h.Transfer(18, 0, R1, 512, make([]byte, 512), false); err != nil {
			t.Fatal(err)
		}
		m.mu.Lock()
		m.irq = true
		m.mu.Unlock()
		if !<-got {
			t.Fatal("the card's interrupt was lost")
		}
		m.mu.Lock()
		m.irq = false
		m.mu.Unlock()
	}
}
