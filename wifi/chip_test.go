package wifi

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/internal/sdhci"
)

var le = binary.LittleEndian

// model is the chip behind SD commands: the SDIO standard's registers, the
// backplane with the memory, and firmware that answers commands and sees one
// access point, "home". It keeps to the number of messages it has room for.
type model struct {
	mu        sync.Mutex
	card      map[uint32]byte
	function1 map[uint32]byte
	regs      map[uint32]uint32
	ram       [ramSize]byte
	reset     [4]byte // the ARM core's vector
	running   bool
	timing    sdhci.Timing

	out       [][]byte // messages to the host
	read      int      // bytes read of the first
	in        []byte   // the message arriving
	seq       uint8    // next from the host
	interrupt chan struct{}

	vars     map[string][]byte
	clm      []byte
	security Security
	ap       accessPoint
	scanID   []byte
	echo     bool // send Ethernet frames back
	single   bool // refuse groups of messages
	groups   bool
	largest  int // group
	damage   int // messages to damage on the way to the host
	damaged  int // messages the host gave up
	silent   int // starts at which the chip does not answer
	starts   int
	slow     bool // scans do not end by themselves
	deaf     bool // scans find nothing and do not end
}

const passphrase = "correct horse"

func newModel() *model {
	return &model{
		card:      map[uint32]byte{},
		function1: map[uint32]byte{},
		regs: map[uint32]uint32{
			chipCommon:                      0x15264345,
			armCore + wrapper + coreControl: 1,
		},
		interrupt: make(chan struct{}, 1),
		vars:      map[string][]byte{"ver": []byte("wl0: test\n\x00"), "clmload_status": make([]byte, 4)},
		security:  WPA2,
	}
}

func (m *model) restart() error {
	m.starts++
	return nil
}

func (m *model) SetClock(int) error       { return nil }
func (m *model) SetBusWidth(int)          {}
func (m *model) SetTiming(t sdhci.Timing) { m.timing = t }
func (m *model) SetVoltage18(bool)        {}
func (m *model) DataLines() uint32        { return 0xf }
func (m *model) WaitCard(timeout time.Duration) bool {
	select {
	case <-m.interrupt:
		return true
	case <-time.After(timeout):
		return false
	}
}

func (m *model) Command(index int, arg uint32, _ sdhci.Response) (r [4]uint32, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch index {
	case 5:
		if 0 < m.starts && m.starts <= m.silent {
			return r, errors.New("no answer")
		}
		r[0] = 0xa1ffff00 // ready, two functions, can do 1.8 V
	case 3:
		r[0] = 1 << 16
	case 7, 11:
	case 52:
		b := []byte{byte(arg)}
		r[0] = m.access(arg, b)
		r[0] |= uint32(b[0])
	default:
		err = fmt.Errorf("unexpected CMD%d", index)
	}
	return r, err
}

func (m *model) Transfer(index int, arg uint32, _ sdhci.Response, blockSize int, data []byte, write bool) (r [4]uint32, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := int(arg & 0x1ff)
	if arg>>27&1 != 0 {
		n *= blockSize
	}
	if index != 53 || n != len(data) || n%2 != 0 || arg>>31 != 0 != write {
		return r, fmt.Errorf("bad CMD%d %#x for %d bytes", index, arg, len(data))
	}
	r[0] = m.access(arg, data)
	return r, nil
}

// access does what CMD52 and CMD53 have in common.
func (m *model) access(arg uint32, p []byte) (flags uint32) {
	write, addr := arg>>31 != 0, arg>>9&0x1ffff
	registers := m.card
	switch arg >> 28 & 7 {
	case backplane:
		if addr < 0x10000 {
			m.backplane(le.Uint32([]byte{0, m.function1[windowLow], m.function1[windowLow+1], m.function1[windowLow+2]})+addr%windowSize, p, write)
			return 0
		}
		registers = m.function1
	case frames:
		if m.card[ioReady]&4 == 0 {
			return 0x800
		}
		m.frames(p, write)
		return 0
	}
	for i := range p {
		a := addr + uint32(i)
		if write {
			registers[a] = p[i]
		}
		p[i] = registers[a]
	}
	switch {
	case !write:
	case addr == ioEnable:
		m.card[ioReady] = p[0] & 2
		if m.running {
			m.card[ioReady] = p[0]
		}
	case addr == clockControl:
		m.function1[addr] |= p[0] << 3 & 0xc0 // clocks run at once
	case addr == frameControl && p[0] == 1:
		m.damaged++
		m.next()
	}
	return 0
}

func (m *model) backplane(addr uint32, p []byte, write bool) {
	switch {
	case addr >= ramStart && addr < ramStart+ramSize:
		mem := m.ram[addr-ramStart:][:len(p)]
		if write {
			copy(mem, p)
		}
		copy(p, mem)
	case addr == 0 && write:
		copy(m.reset[:], p)
	case write:
		v := le.Uint32(p)
		if addr == intStatus {
			v = m.regs[addr] &^ v
		}
		m.regs[addr] = v
		m.running = m.regs[armCore+wrapper+coreReset] == 0 && m.regs[armCore+wrapper+coreControl] == 1
	default:
		le.PutUint32(p, m.regs[addr])
	}
}

func (m *model) frames(p []byte, write bool) {
	if !write {
		clear(p)
		if len(m.out) == 0 {
			return
		}
		m.out[0][9] = m.seq + 8
		copy(p, m.out[0][m.read:])
		if m.damage > 0 && m.read == 0 {
			m.damage--
			p[2] ^= 0x10
			return
		}
		if m.read += len(p); m.read >= len(m.out[0]) {
			m.next()
		}
		return
	}
	m.in = append(m.in, p...)
	size := int(le.Uint16(m.in))
	if le.Uint16(m.in[2:]) != ^uint16(size) {
		panic(fmt.Sprintf("bad header % x", m.in[:headerSize]))
	}
	if len(m.in) < size {
		return
	}
	group := m.in[:size]
	m.in = nil
	if !m.groups {
		m.message(group, 4)
		return
	}
	for n, last := 1, false; !last; n++ {
		size, pad := int(le.Uint16(group[4:]))+4, int(le.Uint16(group[10:]))
		last = group[7] == 1
		if own := int(le.Uint16(group)); n > 1 && (own != size || le.Uint16(group[2:]) != ^uint16(size)) {
			panic(fmt.Sprintf("bad header % x in a group", group[:20]))
		}
		if last != (size+pad == len(group)) {
			panic(fmt.Sprintf("a message of %d+%d bytes, last: %v, in the last %d of a group", size, pad, last, len(group)))
		}
		m.message(group[:size], 12)
		group = group[size+pad:]
		m.largest = max(m.largest, n)
	}
}

// message takes a message whose second part of the header is at h.
func (m *model) message(b []byte, h int) {
	if b[h] != m.seq {
		panic(fmt.Sprintf("bad header % x, want sequence %d", b[:h+8], m.seq))
	}
	m.seq++
	channel, body := b[h+1], b[b[h+3]:]
	if channel == controlChannel {
		m.command(body)
	} else if binary.BigEndian.Uint16(body[4+12:]) == etherEAPOL {
		m.answer(body[4:])
	} else if m.echo {
		m.send(dataChannel, body)
	}
}

func (m *model) next() {
	m.out, m.read = m.out[1:], 0
}

func (m *model) send(channel byte, parts ...[]byte) {
	body := bytes.Join(parts, nil)
	b := le.AppendUint16(nil, uint16(headerSize+2+len(body)))
	b = le.AppendUint16(b, ^le.Uint16(b))
	b = append(b, 0, channel, 0, headerSize+2, 0, 0, 0, 0, 0, 0)
	m.out = append(m.out, append(b, body...))
	if n := len(m.out); n > 1 && len(m.out[n-1]) <= 255*16 {
		m.out[n-2][6] = byte((len(m.out[n-1]) + 15) / 16)
	}
	m.regs[intStatus] |= 1 << 6
	notify(m.interrupt)
}

func (m *model) event(kind, status, reason uint32, flags uint16, data []byte) {
	m.send(eventChannel, []byte{0x20, 0, 0, 0}, eventFrame(kind, status, reason, flags, data))
}

func eventFrame(kind, status, reason uint32, flags uint16, data []byte) []byte {
	be := binary.BigEndian
	b := append(make([]byte, 12), 0x88, 0x6c, 0x80, 1, 0, 0, 0, 0, 0x10, 0x18, 0, 1, 0, 2)
	b = be.AppendUint16(b, flags)
	for _, v := range []uint32{kind, status, reason, 0, uint32(len(data))} {
		b = be.AppendUint32(b, v)
	}
	return append(append(b, make([]byte, 24)...), data...)
}

func (m *model) command(b []byte) {
	h, data := bytes.Clone(b[:16]), b[16:]
	switch cmd := le.Uint32(h); cmd {
	case cmdSetVar:
		name, value, _ := bytes.Cut(data, []byte{0})
		if string(name) == "bus:rxglom" {
			if m.single {
				le.PutUint32(h[12:], 0xffffffe9) // unsupported
			} else {
				defer func() { m.groups = true }()
			}
		}
		m.set(string(name), bytes.Clone(value))
	case cmdGetVar:
		name, _, _ := bytes.Cut(data, []byte{0})
		value, ok := m.vars[string(name)]
		if !ok {
			h[8] |= 1
			le.PutUint32(h[12:], 0xffffffe9) // unsupported
		}
		clear(data)
		copy(data, value)
	case cmdSetSSID:
		m.join(string(data[4:][:data[0]]))
	}
	m.send(controlChannel, h, data)
}

func (m *model) set(name string, value []byte) {
	m.vars[name] = value
	switch name {
	case "clmload":
		m.clm = append(m.clm, value[12:]...)
	case "escan":
		if m.deaf {
			return
		}
		m.scanID = value[6:8]
		end := func(status uint32) {
			m.event(evScan, status, 0, 0, append(make([]byte, 8), m.scanID[0], m.scanID[1], 0, 0))
		}
		if value[4] == 3 {
			end(4)
			return
		}
		m.event(evScan, 8, 0, 0, m.scanData("home", m.security))
		m.event(evScan, 8, 0, 0, m.scanData("other", None))
		if !m.slow {
			end(0)
		}
	}
}

func (m *model) scanData(ssid string, s Security) []byte {
	var elements []byte
	if s == WPA2 {
		elements = append([]byte{48, 20}, rsn(4, 2)...)
	}
	return append(append(make([]byte, 8), m.scanID[0], m.scanID[1], 1, 0), record(ssid, 36, -40-len(ssid), elements)...)
}

func (m *model) join(ssid string) {
	if ssid != "home" {
		m.event(evSetSSID, 3, 0, 0, nil)
		return
	}
	m.event(evLink, 0, 0, 1, nil)
	m.event(evSetSSID, 0, 0, 0, nil)
	if m.security == WPA2 {
		m.ap = newAccessPoint("home", passphrase)
		m.frame(m.ap.start())
	}
}

func (m *model) frame(f []byte) { m.send(dataChannel, []byte{0x20, 0, 0, 0}, f) }

// answer is the access point's side of the handshake.
func (m *model) answer(f []byte) {
	switch next := m.ap.handle(f); {
	case next != nil:
		m.frame(next)
	case !m.ap.joined:
		m.event(evDeauthInd, 0, 15, 0, nil)
		m.event(evLink, 0, 15, 0, nil)
	}
}

func (m *model) do(f func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f()
}

func TestPackNVRAM(t *testing.T) {
	got := packNVRAM([]byte("# board\r\nboardrev=0x1304\r\n\n  a=1,2 # why\n#b=2\nnonsense"))
	want := "boardrev=0x1304\x00a=1,2\x00\x00\x00" + "\x06\x00\xf9\xff"
	if string(got) != want {
		t.Errorf("got %q, want %q", got, want)
	}
	for n := range 5 { // always a zero byte at the end, then whole words
		b := packNVRAM([]byte("k=" + string(make([]byte, n))))
		if len(b)%4 != 0 || int(le.Uint16(b[len(b)-4:]))*4 != len(b)-4 || b[len(b)-5] != 0 {
			t.Errorf("value of %d bytes: % x", n, b)
		}
	}
}

func TestBoot(t *testing.T) {
	m := newModel()
	c := chip{host: m}
	firmware := bytes.Repeat([]byte("0123456789abcdefg"), 10_000) // several windows, odd length
	nvram := packNVRAM([]byte("a=1"))
	if err := c.boot(firmware, nvram); err != nil {
		t.Fatal(err)
	}
	if !m.running || m.timing != sdhci.DDR50 || m.card[busControl] != 2 || m.card[ioReady] != 6 {
		t.Errorf("not running at full speed: %v, %v, % x", m.running, m.timing, m.card)
	}
	if !bytes.HasPrefix(m.ram[:], firmware) || !bytes.HasSuffix(m.ram[:], nvram) || string(m.reset[:]) != "0123" {
		t.Error("memory is wrong")
	}

	m = newModel()
	m.regs[chipCommon] = 0x15294345
	if err := (&chip{host: m}).boot(firmware, nvram); err == nil {
		t.Error("another chip was accepted")
	}
	if err := (&chip{host: newModel()}).boot(make([]byte, ramSize+1), nil); err == nil {
		t.Error("too much firmware was accepted")
	}
}
