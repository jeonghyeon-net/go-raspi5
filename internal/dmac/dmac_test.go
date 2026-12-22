package dmac

import (
	"encoding/binary"
	"slices"
	"sync"
	"testing"
	"time"
)

// model is the controller with its devices: what it writes to a device is
// kept, what it reads from one counts up.
type model struct {
	mu   sync.Mutex
	regs map[uint32]uint32
	mem  map[uint64][]byte // by address
	sent map[uint64][]uint32
	rx   uint32
	irq  chan struct{}
	next uint64
}

func newModel() *model {
	return &model{regs: map[uint32]uint32{}, mem: map[uint64][]byte{}, sent: map[uint64][]uint32{}, irq: make(chan struct{}, 1), next: 0x3e000000}
}

func (m *model) alloc(size, align int) ([]byte, uint64) {
	buf, addr := make([]byte, size), m.next
	m.mem[addr] = buf
	m.next += uint64(size+align-1) &^ uint64(align-1)
	return buf, addr
}

func (m *model) at(addr uint64) []byte {
	for a, buf := range m.mem {
		if addr >= a && addr < a+uint64(len(buf)) {
			return buf[addr-a:]
		}
	}
	return nil
}

func (m *model) Read(off uint32) uint32 {
	m.mu.Lock()
	defer m.mu.Unlock()
	if off == reset {
		return 0
	}
	return m.regs[off]
}

func (m *model) Write(off, v uint32) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case off == enable:
		mask := v >> 8
		v = m.regs[enable]&^mask | v&mask
	case off >= 0x100 && off&0xff == chIntClear:
		m.regs[off-chIntClear+chIntStatus] &^= v
		return
	}
	m.regs[off] = v
}

func (m *model) Wait(time.Duration) bool { <-m.irq; return true }

// move has channel n move one block and reports whether it could.
func (m *model) move(t *testing.T, n uint32) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := 0x100 + n*0x100
	if m.regs[enable]>>n&1 == 0 {
		return false
	}
	it := m.at(uint64(m.regs[r+chList+4])<<32 | uint64(m.regs[r+chList]))
	le := binary.LittleEndian
	src, dst, ctl := le.Uint64(it), le.Uint64(it[8:]), le.Uint64(it[32:])
	status := uint32(intBlock)
	if ctl&valid == 0 {
		status = intInvalid
		m.regs[enable] &^= 1 << n
	} else {
		for i := range le.Uint64(it[16:]) + 1 {
			if ctl&srcFixed != 0 {
				le.PutUint32(m.at(dst)[4*i:], m.rx)
				m.rx++
			} else {
				m.sent[dst] = append(m.sent[dst], le.Uint32(m.at(src)[4*i:]))
			}
		}
		le.PutUint64(it[32:], ctl&^valid)
		m.regs[r+chList], m.regs[r+chList+4] = le.Uint32(it[24:]), le.Uint32(it[28:])
	}
	m.regs[r+chIntStatus] |= status & m.regs[r+chIntEnable]
	if status&m.regs[r+chIntSignal] != 0 {
		select {
		case m.irq <- struct{}{}:
		default:
		}
	}
	return status == intBlock
}

func TestRing(t *testing.T) {
	m := newModel()
	c, err := New(m, m, m.alloc)
	if err != nil {
		t.Fatal(err)
	}
	const words = 8
	out, outAt := m.alloc(3*words*4, 64)
	in, inAt := m.alloc(2*words*4, 64)
	for i := range 3 * words {
		binary.LittleEndian.PutUint32(out[4*i:], uint32(i))
	}
	var played []int
	tx, err := c.Start(Ring{Device: 0xa01c8, Request: 0x20, ToDevice: true, Mem: outAt, Size: 4 * words, Blocks: 3,
		Done: func(n int) { played = append(played, n) }})
	if err != nil {
		t.Fatal(err)
	}
	rx, err := c.Start(Ring{Device: 0xa01c0, Request: 0x1f, Mem: inAt, Size: 4 * words, Blocks: 2})
	if err != nil {
		t.Fatal(err)
	}
	if tx.read(chConfig) != 0xf|0x20<<11 || tx.read(chConfig+4)&7 != 1 || rx.read(chConfig) != 0xf|0x1f<<4 || rx.read(chConfig+4)&7 != 2 {
		t.Error("wrong channel configuration")
	}

	for n := uint64(1); n <= 200; n++ {
		m.move(t, tx.n)
		m.move(t, rx.n)
		if !tx.Wait(n, time.Second) || !rx.Wait(n, time.Second) {
			t.Fatalf("block %d does not arrive", n)
		}
		if got, want := binary.LittleEndian.Uint32(in[(n-1)%2*words*4:]), uint32(n-1)*words; got != want {
			t.Fatalf("block %d starts with %d, want %d", n, got, want)
		}
	}
	sent := m.sent[0xc0_400a_01c8]
	for i, v := range sent {
		if v != uint32(i%(3*words)) {
			t.Fatalf("word %d sent is %d", i, v)
		}
	}
	if len(sent) != 200*words || !slices.Equal(played[:4], []int{0, 1, 2, 0}) {
		t.Errorf("%d words sent, blocks done %v", len(sent), played[:4])
	}
	if rx.Wait(201, 10*time.Millisecond) {
		t.Error("Wait for a block that never comes succeeds")
	}

	// the program is away: the transfer goes on until the list ends, and
	// again when the program is back
	c.mu.Lock()
	moved := 0
	for m.move(t, rx.n) {
		moved++
	}
	c.mu.Unlock()
	if moved != items {
		t.Errorf("%d blocks without the program, want %d", moved, items)
	}
	if !rx.Wait(200+items, time.Second) {
		t.Error("blocks got lost")
	}
	for start := time.Now(); !m.move(t, rx.n); time.Sleep(time.Millisecond) {
		if time.Since(start) > time.Second {
			t.Fatal("the transfer does not go on")
		}
	}

	if err := rx.Stop(); err != nil {
		t.Error(err)
	}
	if m.move(t, rx.n) || rx.Wait(1000, time.Millisecond) {
		t.Error("the channel runs after Stop")
	}
}

// A goroutine with a core of its own does not need the interrupt.
func TestNap(t *testing.T) {
	m := newModel()
	c, _ := New(m, make(never), m.alloc)
	in, inAt := m.alloc(2*16, 64)
	ch, err := c.Start(Ring{Mem: inAt, Size: len(in) / 2, Blocks: 2})
	if err != nil {
		t.Fatal(err)
	}
	naps := 0
	c.Nap = func() bool {
		if naps++; naps%10 == 0 {
			m.move(t, ch.n)
		}
		return true
	}
	for n := uint64(1); n <= 2*items; n++ {
		if !ch.Wait(n, time.Second) {
			t.Fatalf("block %d does not arrive", n)
		}
	}
	if naps != 10*2*items {
		t.Errorf("%d naps", naps)
	}
	c.Nap = func() bool { return true }
	if ch.Wait(1000, time.Millisecond) {
		t.Error("Wait for a block that never comes succeeds")
	}
	c.Nap = func() bool { return false }
	if ch.Wait(1000, time.Millisecond) {
		t.Error("Wait for a block that never comes succeeds")
	}
}

// never is an interrupt that does not come.
type never chan struct{}

func (n never) Wait(time.Duration) bool { <-n; return true }

func TestChannels(t *testing.T) {
	m := newModel()
	c, _ := New(m, m, m.alloc)
	r := Ring{Size: 16, Blocks: 2}
	var last *Channel
	for range channels {
		ch, err := c.Start(r)
		if err != nil {
			t.Fatal(err)
		}
		last = ch
	}
	if _, err := c.Start(r); err == nil {
		t.Error("a ninth channel starts")
	}
	last.Stop()
	if _, err := c.Start(r); err != nil {
		t.Error(err)
	}
	for _, r := range []Ring{{Size: 8, Blocks: 2}, {Size: 24, Blocks: 2}, {Size: 16, Blocks: 1}, {Size: 16, Blocks: 65}} {
		if _, err := c.Start(r); err == nil {
			t.Errorf("%+v starts", r)
		}
	}
}
