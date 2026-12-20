package usb

import (
	"encoding/binary"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

// model is an xHCI controller with the parameters of RP1's: registers, the
// rings and contexts in shared memory, and devices at its ports.
type model struct {
	t  *testing.T
	mu sync.Mutex

	regs   map[uint32]uint32
	ram    []byte // at address ramBase
	used   int
	irq    chan struct{}
	ports  [4]*gadget
	portsc [4]uint32

	cmd        cursor
	event      int
	eventCycle uint32
	slots      [65]*modelSlot
	errors     int // transfers the model refused
}

const ramBase = 0x3e000000

type cursor struct {
	addr  uint64
	cycle uint32
}

type modelSlot struct {
	dev   *gadget
	ctx   uint64
	rings [32]cursor
	state [32]uint32 // 0 disabled, 1 running, 2 halted, 3 stopped
}

// gadget is a device: descriptors, control requests and one function per
// endpoint.
type gadget struct {
	speed      Speed
	descriptor []byte
	config     []byte
	control    func(setup [8]byte, data []byte) ([]byte, bool) // false: stall
	// endpoint handles a transfer by context index; a negative result is a
	// stall, and -2 means not now
	endpoint map[uint32]func(buf []byte) int
	children map[int]*gadget // a hub's
	status   [9]uint32       // its ports
	address  bool
	slot     []uint32 // slot context at the last command
}

func newModel(t *testing.T) *model {
	m := &model{t: t, regs: map[uint32]uint32{}, ram: make([]byte, 8<<20), irq: make(chan struct{}, 1), eventCycle: 1}
	m.regs[gsnpsid] = 0x5533330a
	for i, v := range []uint32{0x01100040, 0x03000440, 0x140000f1, 0x07ff000a, 0x0240fe6d, 0x2000, 0x1000} {
		m.regs[uint32(i)*4] = v
	}
	copyRegs := func(off uint32, v ...uint32) {
		for i, v := range v {
			m.regs[off+uint32(i)*4] = v
		}
	}
	copyRegs(0x900, 0x02000402, 0x20425355, 0x0202)
	copyRegs(0x910, 0x03000002, 0x20425355, 0x0101)
	m.regs[0x40+usbsts] = stopped
	return m
}

func (m *model) alloc(size, align int) ([]byte, uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.used = (m.used + align - 1) / align * align
	b := m.ram[m.used:][:size:size]
	m.used += size
	return b, ramBase + uint64(m.used-size)
}

// words returns shared memory. The driver's side is synchronised by the
// mutex: each of its register accesses takes it.
func (m *model) words(addr uint64, n int) []uint32 {
	if addr < ramBase || addr+uint64(n)*4 > ramBase+uint64(len(m.ram)) || addr&3 != 0 {
		m.t.Errorf("controller accesses %#x", addr)
		return make([]uint32, n)
	}
	return unsafe.Slice((*uint32)(unsafe.Pointer(&m.ram[addr-ramBase])), n)
}

func (m *model) Wait(timeout time.Duration) bool { <-m.irq; return true }

func (m *model) Read(off uint32) uint32 {
	m.mu.Lock()
	defer m.mu.Unlock()
	if off >= 0x40+portsc && off < 0x40+portsc+0x30 && off&15 == 0 {
		return m.portsc[(off-0x40-portsc)/16+1]
	}
	return m.regs[off]
}

func (m *model) Write(off, v uint32) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case off == 0x40+usbcmd:
		if v&2 != 0 {
			v = 0
			for p := range m.portsc {
				m.portsc[p] = 1 << 9
			}
		}
		m.regs[0x40+usbsts] = ^v & 1
	case off == 0x40+usbsts:
		v = m.regs[off] &^ (v & (1 << 3))
	case off == 0x40+crcr && v&4 == 0:
		m.cmd = cursor{uint64(v) &^ 63, v & 1}
	case off == 0x1000+iman:
		v &^= 1
	case off >= 0x40+portsc && off < 0x40+portsc+0x30 && off&15 == 0:
		m.writePort(int(off-0x40-portsc)/16+1, v)
	case off == 0x2000:
		m.commands()
	case off > 0x2000 && off < 0x2100:
		m.transfers((off-0x2000)/4, v)
	}
	m.regs[off] = v
}

func (m *model) emit(ptr uint64, code, extra, kind uint32) {
	seg := m.words(uint64(m.regs[0x1000+erstba]), 4)
	e := m.words(uint64(seg[0])+uint64(m.event)*16, 4)
	e[0], e[1], e[2] = uint32(ptr), 0, code<<24|extra&0xffffff
	atomic.StoreUint32(&e[3], kind|m.eventCycle)
	if m.event++; m.event == int(seg[2]) {
		m.event = 0
		m.eventCycle ^= 1
	}
	select {
	case m.irq <- struct{}{}:
	default:
	}
}

// next takes a TRB from a ring.
func (m *model) next(c *cursor) (trb, uint64, bool) {
	for {
		w := m.words(c.addr, 4)
		control := atomic.LoadUint32(&w[3])
		if control&1 != c.cycle {
			return trb{}, 0, false
		}
		t, at := trb{uint64(w[1])<<32 | uint64(w[0]), w[2], control}, c.addr
		if c.addr += 16; t.kind() != trbLink {
			return t, at, true
		}
		c.addr = t.ptr
		if t.control&2 != 0 {
			c.cycle ^= 1
		}
	}
}

func (m *model) writePort(p int, v uint32) {
	s := &m.portsc[p]
	*s &^= v & (0x7f << 17)
	*s = *s&^(1<<9) | v&(1<<9)
	if v>>4&1 != 0 && *s&1 != 0 { // reset
		*s |= 1<<1 | 1<<21
		m.ports[p].address = false
		m.emit(uint64(p)<<24, 1, 0, evPort<<10)
	}
}

// plug connects a device to a root port, nil unplugs.
func (m *model) plug(p int, g *gadget) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ports[p] = g
	m.portsc[p] = 1<<9 | 1<<17
	if g != nil {
		m.portsc[p] |= 1 | uint32(g.speed)<<10
		if g.speed >= Super {
			m.portsc[p] |= 1 << 1
		}
	}
	m.emit(uint64(p)<<24, 1, 0, evPort<<10)
}

// find follows a slot context's root port and route to the device.
func (m *model) find(slot []uint32) *gadget {
	g := m.ports[slot[1]>>16&3]
	for route := slot[0] & 0xfffff; route != 0 && g != nil; route >>= 4 {
		g = g.children[int(route&15)]
	}
	return g
}

func (m *model) commands() {
	for {
		t, at, ok := m.next(&m.cmd)
		if !ok {
			return
		}
		id, ep := t.control>>24, t.control>>16&31
		code := uint32(1)
		s := m.slots[id]
		if t.kind() != cmdNoOp && t.kind() != cmdEnableSlot && s == nil {
			m.emit(at, 11, 0, evCommand<<10|id<<24)
			continue
		}
		switch t.kind() {
		case cmdEnableSlot:
			for id = 1; m.slots[id] != nil; id++ {
			}
			m.slots[id] = &modelSlot{}
		case cmdDisableSlot:
			m.slots[id] = nil
		case cmdAddress:
			in := m.words(t.ptr, 33*16)
			g := m.find(in[16:])
			if g == nil || g.speed != Speed(in[16]>>20&15) || g.address || in[1] != 3 {
				code = 4
				break
			}
			g.address, s.dev = true, g
			g.slot = append([]uint32(nil), in[16:20]...)
			s.ctx = uint64(m.words(uint64(m.regs[0x40+dcbaap])+uint64(id)*8, 1)[0])
			m.enable(s, in, 1)
		case cmdEvaluate, cmdConfigure:
			in := m.words(t.ptr, 33*16)
			s.dev.slot = append([]uint32(nil), in[16:20]...)
			if t.kind() == cmdEvaluate {
				break
			}
			for i := uint32(2); i < 32; i++ {
				if in[0]>>i&1 != 0 {
					s.state[i] = 0
				}
				if in[1]>>i&1 != 0 {
					if s.state[i] != 0 {
						m.t.Errorf("endpoint %d added twice", i)
					}
					m.enable(s, in, i)
				}
			}
		case cmdStopEndpoint:
			if code = 19; s.state[ep] == 1 {
				s.state[ep], code = 3, 1
				m.emit(s.rings[ep].addr, 26, 0, evTransfer<<10|id<<24|ep<<16)
			}
		case cmdResetEndpoint:
			if code = 19; s.state[ep] == 2 {
				s.state[ep], code = 3, 1
			}
		case cmdSetDequeue:
			if code = 19; s.state[ep] == 3 {
				s.rings[ep], s.state[ep], code = cursor{t.ptr &^ 15, uint32(t.ptr & 1)}, 1, 1
			}
		}
		m.emit(at, code, 0, evCommand<<10|id<<24)
	}
}

func (m *model) enable(s *modelSlot, in []uint32, i uint32) {
	ep := in[(i+1)*16:]
	s.rings[i], s.state[i] = cursor{uint64(ep[2]) &^ 15, ep[2] & 1}, 1
}

func (m *model) transfers(id, ep uint32) {
	s := m.slots[id]
	if s == nil || s.state[ep] == 0 || s.state[ep] == 2 {
		m.t.Errorf("doorbell for slot %d endpoint %d", id, ep)
		return
	}
	s.state[ep] = 1
	if m.find(m.slotOf(s)) != s.dev { // unplugged
		return
	}
	report := func(at uint64, code, left uint32) { m.emit(at, code, left, evTransfer<<10|id<<24|ep<<16) }
	for s.state[ep] == 1 {
		before := s.rings[ep]
		t, at, ok := m.next(&s.rings[ep])
		if !ok {
			return
		}
		if ep == 1 {
			m.controlTransfer(s, t, report)
			continue
		}
		var td []trb
		var ats []uint64
		var buf []byte
		for {
			td, ats = append(td, t), append(ats, at)
			n := t.status & 0x1ffff
			if t.ptr>>16 != (t.ptr+uint64(max(n, 1))-1)>>16 {
				m.t.Errorf("buffer %#x+%d crosses 64 KiB", t.ptr, n)
			}
			buf = append(buf, m.ram[t.ptr-ramBase:][:n]...)
			if t.control&trbChain == 0 {
				break
			}
			if t, at, ok = m.next(&s.rings[ep]); !ok {
				m.t.Fatal("chain without an end")
			}
		}
		handle := s.dev.endpoint[ep]
		if handle == nil {
			m.t.Fatalf("no endpoint %d", ep)
		}
		n := handle(buf)
		if n == -2 {
			s.rings[ep] = before
			return
		}
		if n < 0 {
			s.state[ep] = 2
			report(ats[0], 6, uint32(len(buf)))
			return
		}
		for i, t := range td {
			size := int(t.status & 0x1ffff)
			k := copy(m.ram[t.ptr-ramBase:][:size], buf[:n])
			buf, n = buf[k:], n-k
			if k < size {
				report(ats[i], 13, uint32(size-k))
				if last := len(td) - 1; i < last { // what controllers add
					report(ats[last], 1, 0)
				}
				break
			}
			if t.control&trbIOC != 0 {
				report(ats[i], 1, 0)
			}
		}
	}
}

func (m *model) slotOf(s *modelSlot) []uint32 { return s.dev.slot }

func (m *model) controlTransfer(s *modelSlot, t trb, report func(uint64, uint32, uint32)) {
	if t.kind() != trbSetup || t.control&trbIDT == 0 {
		m.t.Fatalf("not a set-up stage: %+v", t)
	}
	var setup [8]byte
	binary.LittleEndian.PutUint64(setup[:], t.ptr)
	size := int(binary.LittleEndian.Uint16(setup[6:]))
	stage, at, _ := m.next(&s.rings[1])
	data, dataAt := stage, at
	var out []byte
	if size > 0 {
		if stage.kind() != trbData || stage.control>>16&1 != uint32(setup[0]>>7) || int(stage.status&0x1ffff) != size {
			m.t.Fatalf("bad data stage %+v", stage)
		}
		out = m.ram[stage.ptr-ramBase:][:size]
		stage, at, _ = m.next(&s.rings[1])
	}
	if stage.kind() != trbStatus {
		m.t.Fatalf("no status stage %+v", stage)
	}
	answer, ok := s.dev.request(setup, out)
	if !ok {
		s.state[1] = 2
		report(dataAt, 6, 0)
		return
	}
	if setup[0]&In != 0 && size > 0 {
		if n := copy(m.ram[data.ptr-ramBase:][:size], answer); n < size {
			report(dataAt, 13, uint32(size-n))
		}
	}
	report(at, 1, 0)
}

// request answers the standard and hub requests.
func (g *gadget) request(setup [8]byte, data []byte) ([]byte, bool) {
	if g.control != nil {
		if b, ok := g.control(setup, data); ok {
			return b, true
		}
	}
	port := int(setup[4])
	switch [2]byte(setup[:2]) {
	case [2]byte{In, 6}:
		switch setup[3] {
		case descDevice:
			return g.descriptor, true
		case descConfig:
			return g.config, true
		case descString:
			if setup[2] == 0 {
				return []byte{4, 3, 9, 4}, true
			}
			return []byte{10, 3, 'N', 0, 'o', 0, ' ', 0, '0' + setup[2], 0}, true
		}
	case [2]byte{0, 9}, [2]byte{ToInterface, 11}, [2]byte{ToEndpoint, 1}:
		return nil, true
	case [2]byte{In | Class, 6}:
		return []byte{9, descHub, 4, 0x60, 0, 1, 0, 0, 0}, g.children != nil
	case [2]byte{In | toPort, 0}:
		return binary.LittleEndian.AppendUint32(nil, g.status[port]), g.children != nil
	case [2]byte{toPort, 3}:
		switch setup[2] {
		case portPower:
			g.status[port] |= 1 << 8
		case portReset:
			g.status[port] |= 1<<1 | 1<<20
			g.children[port].address = false
		}
		return nil, true
	case [2]byte{toPort, 1}:
		g.status[port] &^= 1 << setup[2]
		return nil, true
	}
	return nil, false
}
