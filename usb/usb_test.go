package usb

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math/rand"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

func startModel(t *testing.T) (*model, *controller, <-chan *Device) {
	m := newModel(t)
	devices := make(chan *Device)
	c := &controller{name: "0", w: m, line: m, dma: m.alloc, devices: devices}
	if err := c.start(); err != nil {
		t.Fatal(err)
	}
	return m, c, devices
}

func arrival(t *testing.T, devices <-chan *Device) *Device {
	t.Helper()
	select {
	case d := <-devices:
		if d.Err != nil {
			t.Fatal(d.Err)
		}
		return d
	case <-time.After(5 * time.Second):
		t.Fatal("no device")
		return nil
	}
}

func deviceDescriptor(class, size0 byte) []byte {
	return []byte{18, 1, 0, 2, class, 0, 0, size0, 0x34, 0x12, 0x78, 0x56, 0, 1, 1, 2, 3, 1}
}

func configDescriptor(b ...byte) []byte {
	b = append([]byte{9, 2, 0, 0, 1, 1, 0, 0x80, 50}, b...)
	binary.LittleEndian.PutUint16(b[2:], uint16(len(b)))
	return b
}

// echo is a device whose bulk endpoint 0x81 returns what 0x02 received.
type echo struct {
	gadget
	fifo  []byte
	stall atomic.Bool
	quiet atomic.Bool
}

func newEcho(speed Speed) *echo {
	e := &echo{}
	e.speed, e.descriptor = speed, deviceDescriptor(0xff, 64)
	if speed == Super {
		e.descriptor[7] = 9
	}
	e.config = configDescriptor(9, 4, 0, 0, 2, 0xfe, 1, 2, 0, 7, 5, 0x81, 2, 0, 2, 0, 7, 5, 0x02, 2, 0, 2, 0)
	e.endpoint = map[uint32]func([]byte) int{
		3: func(b []byte) int {
			if e.stall.Swap(false) {
				return -1
			}
			if e.quiet.Load() {
				return -2
			}
			n := copy(b, e.fifo)
			e.fifo = e.fifo[n:]
			return n
		},
		4: func(b []byte) int { e.fifo = append(e.fifo, b...); return len(b) },
	}
	return e
}

func TestTransfers(t *testing.T) {
	m, _, devices := startModel(t)
	e := newEcho(High)
	m.plug(2, &e.gadget)
	d := arrival(t, devices)
	if got, want := d.String(), "0-2: 1234:5678 No 1 No 2 (high speed)"; got != want || d.Serial != "No 3" {
		t.Errorf("%q, want %q", got, want)
	}
	in, out := d.Interfaces[0].Endpoints[0], d.Interfaces[0].Endpoints[1]
	r := rand.New(rand.NewSource(1))
	for i := range 200 { // several times around every ring
		p := make([]byte, r.Intn(3000)+1)
		if i%20 == 0 {
			p = make([]byte, r.Intn(600<<10)+1)
		}
		r.Read(p)
		if n, err := out.Write(p); n != len(p) || err != nil {
			t.Fatal(n, err)
		}
		q := make([]byte, len(p))
		if _, err := io.ReadFull(in, q); err != nil || !bytes.Equal(p, q) {
			t.Fatalf("%d bytes came back different: %v", len(p), err)
		}
	}
	// a short read keeps the rest of the packet
	out.Write([]byte("hello"))
	a, b := make([]byte, 2), make([]byte, 10)
	if n, _ := in.Read(a); n != 2 || string(a) != "he" {
		t.Errorf("%d %q", n, a)
	}
	if n, _ := in.Read(b); string(b[:n]) != "llo" {
		t.Errorf("%q", b[:n])
	}
	if _, err := in.Write(a); err == nil {
		t.Error("wrote to an IN endpoint")
	}
}

func TestErrors(t *testing.T) {
	m, _, devices := startModel(t)
	e := newEcho(Super)
	m.plug(1, &e.gadget)
	d := arrival(t, devices)
	in, out := d.Interfaces[0].Endpoints[0], d.Interfaces[0].Endpoints[1]
	b := make([]byte, 10)

	e.stall.Store(true)
	if _, err := in.Read(b); !errors.Is(err, ErrStall) {
		t.Error("stall:", err)
	}
	if _, err := d.Control(In|Vendor, 99, 0, 0, b); !errors.Is(err, ErrStall) {
		t.Error("unknown request:", err)
	}
	out.Write([]byte("after"))
	if n, err := in.Read(b); string(b[:n]) != "after" || err != nil {
		t.Errorf("%q %v", b[:n], err)
	}

	e.quiet.Store(true)
	in.Timeout = 20 * time.Millisecond
	if _, err := in.Read(b); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Error("timeout:", err)
	}
	if err := in.Reset(); err != nil {
		t.Error(err)
	}
	e.quiet.Store(false)
	out.Write([]byte("again"))
	if n, err := in.Read(b); string(b[:n]) != "again" || err != nil {
		t.Errorf("%q %v", b[:n], err)
	}

	e.quiet.Store(true)
	in.Timeout = 0
	time.AfterFunc(20*time.Millisecond, func() { m.plug(1, nil) })
	if _, err := in.Read(b); !errors.Is(err, ErrGone) {
		t.Error("unplugged:", err)
	}
	<-d.Gone()
	if _, err := d.Control(In, 6, 0x100, 0, b); !errors.Is(err, ErrGone) {
		t.Error("control after unplugging:", err)
	}
}

func TestMemoryIsRecycled(t *testing.T) {
	m, c, devices := startModel(t)
	used := 0
	for i := range 8 {
		e := newEcho(High)
		m.plug(3, &e.gadget)
		d := arrival(t, devices)
		d.Interfaces[0].Endpoints[1].Write(make([]byte, 100<<10))
		m.plug(3, nil)
		<-d.Gone()
		for start := time.Now(); ; time.Sleep(time.Millisecond) { // until the slot is free
			c.mu.Lock()
			free := c.slots[1] == nil && len(c.free[128<<10]) == 1
			c.mu.Unlock()
			if free {
				break
			}
			if time.Since(start) > 5*time.Second {
				t.Fatal("slot or memory not released")
			}
		}
		m.mu.Lock()
		if i > 0 && m.used != used {
			t.Errorf("round %d: %d bytes used, before %d", i, m.used, used)
		}
		used = m.used
		m.mu.Unlock()
	}
}

func TestHub(t *testing.T) {
	m, _, devices := startModel(t)
	slow, fast := newEcho(Low), newEcho(High)
	slow.descriptor[7] = 8
	hub := &gadget{speed: High, descriptor: deviceDescriptor(classHub, 64),
		config:   configDescriptor(9, 4, 0, 0, 1, classHub, 0, 1, 0, 7, 5, 0x81, 3, 1, 0, 12),
		children: map[int]*gadget{3: &slow.gadget},
		status:   [9]uint32{3: 1 | 1<<9 | 1<<16}}
	report := byte(1 << 3)
	hub.endpoint = map[uint32]func([]byte) int{3: func(b []byte) int {
		if report == 0 {
			return -2
		}
		b[0], report = report, 0
		return 1
	}}
	m.plug(2, hub)
	h := arrival(t, devices)
	d := arrival(t, devices)
	if d.Path != "0-2.3" || d.Speed != Low {
		t.Errorf("%v", d)
	}
	m.mu.Lock()
	hubSlot := uint32(0)
	for i, s := range m.slots {
		if s != nil && s.dev == hub {
			hubSlot = uint32(i)
		}
	}
	// route string, root port, transaction translator
	if s := slow.slot; s[0]&0xfffff != 3 || s[1]>>16&0xff != 2 || s[2] != 3<<8|hubSlot {
		t.Errorf("slot context of the device %#x, hub in slot %d", s, hubSlot)
	}
	if s := hub.slot; s[0]>>26&1 != 1 || s[1]>>24 != 4 || s[2] != 3<<16 {
		t.Errorf("slot context of the hub %#x", s)
	}
	// another one on port 1, reported by the interrupt endpoint
	hub.children[1] = &fast.gadget
	hub.status[1] |= 1 | 1<<10 | 1<<16
	report = 1 << 1
	m.transfers(hubSlot, 3)
	m.mu.Unlock()
	d2 := arrival(t, devices)
	if d2.Path != "0-2.1" || d2.Speed != High || fast.slot[2] != 0 {
		t.Errorf("%v, slot context %#x", d2, fast.slot)
	}
	m.plug(2, nil)
	for _, d := range []*Device{h, d, d2} {
		select {
		case <-d.Gone():
		case <-time.After(5 * time.Second):
			t.Errorf("%v stays", d)
		}
	}
}

func TestIsochronous(t *testing.T) {
	m, _, devices := startModel(t)
	var played []byte
	count := byte(0)
	g := &gadget{speed: Full, descriptor: deviceDescriptor(0, 8),
		config: configDescriptor(
			9, 4, 0, 0, 0, 1, 2, 0, 0,
			9, 4, 0, 1, 2, 1, 2, 0, 0, 9, 5, 0x01, 1, 200, 0, 1, 0, 0, 7, 0x25, 1, 1, 0, 0, 0, 9, 5, 0x82, 1, 200, 0, 1, 0, 0)}
	g.endpoint = map[uint32]func([]byte) int{
		2: func(b []byte) int { played = append(played, b...); return len(b) },
		5: func(b []byte) int { count++; b[0] = count; return 1 + int(count%3) },
	}
	m.plug(2, g)
	d := arrival(t, devices)
	out, in := d.Interfaces[1].Endpoints[0], d.Interfaces[1].Endpoints[1]
	if _, err := out.Write([]byte{1}); !errors.Is(err, os.ErrClosed) {
		t.Error("before Select:", err)
	}
	tried := make(chan struct{})
	go func() { // at the same time as Select
		defer close(tried)
		for range 100 {
			out.Write(nil)
		}
	}()
	if err := d.Interfaces[1].Select(); err != nil {
		t.Fatal(err)
	}
	<-tried
	if len(out.Extra) != 7 || out.Interval() != time.Millisecond {
		t.Errorf("endpoint %+v", out)
	}
	var sent []byte
	for i := range 1000 {
		p := bytes.Repeat([]byte{byte(i)}, 170+i%10)
		sent = append(sent, p...)
		if n, err := out.Write(p); n != len(p) || err != nil {
			t.Fatal(n, err)
		}
	}
	for i := range 600 {
		b := make([]byte, 200)
		if n, err := in.Read(b); n != 1+int(byte(i+1)%3) || b[0] != byte(i+1) || err != nil {
			t.Fatalf("packet %d: %d bytes, number %d, %v", i, n, b[0], err)
		}
	}
	if err := out.Flush(); err != nil || out.pending != 0 {
		t.Error("Flush:", err, out.pending)
	}
	m.mu.Lock()
	if !bytes.Equal(played, sent) {
		t.Error("played other samples than sent")
	}
	g.endpoint[5] = func([]byte) int { return -2 }
	m.mu.Unlock()
	failed := make(chan error)
	go func() {
		b := make([]byte, 200)
		for {
			if _, err := in.Read(b); err != nil {
				failed <- err
				return
			}
		}
	}()
	if err := d.Interfaces[0].Select(); err != nil {
		t.Fatal(err)
	}
	if err := <-failed; !errors.Is(err, os.ErrClosed) {
		t.Error("after the stream ended:", err)
	}
}

func TestDescriptors(t *testing.T) {
	good := configDescriptor(
		8, 11, 0, 2, 1, 1, 0, 0, // interface association, before any interface
		9, 4, 2, 1, 1, 3, 1, 2, 0, 9, 0x21, 1, 1, 0, 1, 0x22, 63, 0,
		7, 5, 0x83, 1, 0, 0x14, 1, 6, 0x30, 4, 2, 0, 12)
	all, err := parseConfig(good)
	if err != nil || len(all) != 1 {
		t.Fatal(all, err)
	}
	i := all[0]
	if i.Number != 2 || i.Alternate != 1 || i.Class != 3 || len(Descriptors(i.Extra)) != 1 {
		t.Errorf("%+v", i)
	}
	if e := i.Endpoints[0]; e.id() != 7 || e.Type != Isochronous || e.MaxPacket != 1024 || e.burst != 4 || e.mult != 2 || e.perInterval() != 15360 {
		t.Errorf("%+v", e)
	}
	for n := 10; n < len(good); n++ {
		parseConfig(good[:n]) // must not panic
	}
	for _, bad := range [][]byte{{0}, {9, 4}, {1, 1}, configDescriptor(9, 4, 0, 0, 1, 3, 0, 0, 0, 7, 5, 0x81, 3, 0, 0, 1)} {
		if _, err := parseConfig(bad); err == nil {
			t.Errorf("% x accepted", bad)
		}
	}
}

func FuzzDescriptors(f *testing.F) {
	f.Add(configDescriptor(9, 4, 0, 0, 1, 3, 0, 0, 0, 7, 5, 0x81, 3, 8, 0, 1))
	f.Fuzz(func(t *testing.T, b []byte) {
		all, _ := parseConfig(b)
		for _, i := range all {
			Descriptors(i.Extra)
		}
	})
}

func TestInterval(t *testing.T) {
	for _, tt := range []struct {
		speed    Speed
		kind     Type
		interval uint8
		want     time.Duration
	}{
		{Full, Interrupt, 10, 8 * time.Millisecond}, {Low, Interrupt, 8, 8 * time.Millisecond},
		{Full, Interrupt, 1, time.Millisecond}, {Full, Interrupt, 255, 128 * time.Millisecond},
		{High, Interrupt, 4, time.Millisecond}, {High, Isochronous, 1, 125 * time.Microsecond},
		{Full, Isochronous, 1, time.Millisecond}, {Super, Interrupt, 9, 32 * time.Millisecond},
	} {
		e := &Endpoint{Type: tt.kind, interval: tt.interval, d: &Device{Speed: tt.speed}}
		if got := e.Interval(); got != tt.want {
			t.Errorf("%v type %d interval %d: %v, want %v", tt.speed, tt.kind, tt.interval, got, tt.want)
		}
	}
}
