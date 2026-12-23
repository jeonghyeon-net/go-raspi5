package bluetooth

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"tinygo.org/x/bluetooth/ble"
	"tinygo.org/x/bluetooth/hci"
)

var (
	serviceA = MustUUID("7a1f0001-5b0c-4d4e-9a57-3f1c2b6d8e90")
	charA    = MustUUID("7a1f0002-5b0c-4d4e-9a57-3f1c2b6d8e90")
)

func within(t *testing.T, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

func receive[T any](t *testing.T, c <-chan T) (v T) {
	t.Helper()
	select {
	case v = <-c:
	case <-time.After(5 * time.Second):
		t.Fatal("timeout")
	}
	return v
}

func TestEncode(t *testing.T) {
	data, response, err := Advertisement{Services: []UUID{UUID16(0x180f)}, Manufacturer: []byte{0xff, 0xff, 7}}.encode("pi")
	if want := []byte("\x02\x01\x06\x03\x03\x0f\x18\x04\xff\xff\xff\x07\x03\x09pi"); err != nil || response != nil || !bytes.Equal(data, want) {
		t.Errorf("% x, % x, %v", data, response, err)
	}
	if _, response, err := (Advertisement{Services: []UUID{serviceA}}).encode("a longer name"); err != nil || string(response) != "\x0e\x09a longer name" {
		t.Errorf("% x, %v", response, err)
	}
	for _, name := range []string{strings.Repeat("x", 30), "x"} {
		if _, _, err := (Advertisement{Services: []UUID{serviceA, charA}}).encode(name); err == nil {
			t.Error("too long an advertisement is accepted")
		}
	}
}

func TestParseReport(t *testing.T) {
	r := hci.AdvertisementReport{Type: 0, AddressType: 1, RSSI: -70}
	fill := func(s string) { r.DataLen = uint8(copy(r.Data[:], s)) }
	fill("\x02\x01\x06\x05\x02\x0f\x18\x0a\x18\x03\x08hi\x04\xff\x4c\x00\x01")
	s := parseReport(&r)
	if s.Name != "hi" || !slices.Equal(s.Services, []UUID{UUID16(0x180f), UUID16(0x180a)}) ||
		!bytes.Equal(s.Manufacturer, []byte{0x4c, 0, 1}) || s.RSSI != -70 || !s.Connectable || !s.Address.IsRandom() {
		t.Errorf("%+v", s)
	}
	for _, bad := range []string{"", "\x00", "\x05", "\x05\x09ab", "\x01\x03", "\x02\x03\x01", "\xff\x09a"} {
		fill(bad)
		if s := parseReport(&r); len(s.Services) > 0 || s.Name != "" {
			t.Errorf("% x: %+v", bad, s)
		}
	}
}

// TestGATT is the life of a peripheral a and a central b.
func TestGATT(t *testing.T) {
	a, b, ca, cb := pair(t)
	ca.air.Lock()
	ca.fragment, cb.fragment = 27, 27 // like a phone without longer packets
	ca.air.Unlock()

	written := make(chan []byte, 1)
	c := &Characteristic{UUID: charA, Flags: Read | Write | Notify, OnWrite: func(v []byte) error {
		if len(v) == 0 {
			return errors.New("empty")
		}
		written <- v
		return nil
	}}
	c.Set([]byte("first"))
	fixed := &Characteristic{UUID: UUID16(0x2a19), Flags: Read}
	if err := errors.Join(a.AddService(serviceA, c), a.AddService(UUID16(0x180f), fixed)); err != nil {
		t.Fatal(err)
	}
	visitors := make(chan *Device, 1)
	a.OnConnect(func(d *Device) { visitors <- d })
	if err := a.Advertise(Advertisement{Services: []UUID{serviceA}}); err != nil {
		t.Fatal(err)
	}
	if err := a.AddService(serviceA); err == nil {
		t.Error("AddService while advertising is accepted")
	}

	var found []ScanResult
	ctx, cancel := context.WithCancel(within(t, 5*time.Second))
	if err := b.Scan(ctx, func(r ScanResult) {
		if found = append(found, r); len(found) == 2 {
			cancel()
		}
	}); err != nil || len(found) != 2 {
		t.Fatal(found, err)
	}
	i := slices.IndexFunc(found, func(r ScanResult) bool { return slices.Contains(r.Services, serviceA) })
	if i < 0 || found[i].RSSI != -60 || found[i].Name+found[1-i].Name != "a" {
		t.Fatalf("%+v", found)
	}

	for round := range 2 { // advertising goes on after a connection
		d, err := b.Connect(within(t, 5*time.Second), found[0].Address)
		if err != nil {
			t.Fatal(err)
		}
		visitor := receive(t, visitors)
		if visitor.Address.MAC != (ble.MAC{2, 2, 2, 2, 2, 2}) {
			t.Errorf("visitor %v", visitor.Address)
		}

		services, err := d.Services()
		if err != nil || len(services) != 3 || services[1].UUID != serviceA || len(services[0].Characteristics) != 2 {
			t.Fatalf("%+v, %v", services, err)
		}
		r, err := d.Characteristic(serviceA, charA)
		if err != nil {
			t.Fatal(err)
		}
		if r.Flags != Read|Write|Notify {
			t.Errorf("flags %#x", r.Flags)
		}
		if v, err := r.Read(); err != nil || !bytes.Equal(v, c.Get()) {
			t.Errorf("read %q, %v", v, err)
		}
		long := bytes.Repeat([]byte{byte(round)}, maxValue)
		if err := r.Write(long); err != nil || !bytes.Equal(receive(t, written), long) || !bytes.Equal(c.Get(), long) {
			t.Errorf("write: %v", err)
		}
		if err := r.Write(nil); !errors.Is(err, ble.ErrAttWriteNotPermitted) || len(c.Get()) != maxValue {
			t.Errorf("refused write: %v", err)
		}

		got := make(chan []byte, 10)
		if err := r.Subscribe(func(v []byte) { got <- v }); err != nil {
			t.Fatal(err)
		}
		if err := c.Set([]byte("news")); err != nil || string(receive(t, got)) != "news" {
			t.Errorf("notification: %v", err)
		}
		if round == 0 {
			if err := r.Subscribe(nil); err != nil {
				t.Fatal(err)
			}
			c.Set([]byte("unheard"))
			if v, err := r.Read(); string(v) != "unheard" || err != nil || len(got) != 0 {
				t.Errorf("after unsubscribing: %q, %v, %d notifications", v, err, len(got))
			}
		}
		if f, err := d.Characteristic(UUID16(0x180f), UUID16(0x2a19)); err != nil {
			t.Error(err)
		} else if err := f.Subscribe(func([]byte) {}); err == nil {
			t.Error("subscribed to a characteristic that does not notify")
		}
		if _, err := d.Characteristic(serviceA, serviceA); err == nil {
			t.Error("found a characteristic that does not exist")
		}

		// either side can leave
		leaver, other := d, visitor
		if round == 1 {
			leaver, other = visitor, d
		}
		if err := leaver.Close(); err != nil {
			t.Fatal(err)
		}
		receive(t, other.Done())
		if !errors.Is(other.Err(), ble.DisconnectRemoteUser) {
			t.Errorf("left because of %v", other.Err())
		}
		if _, err := r.Read(); err == nil {
			t.Error("read without a connection")
		}
		c.mu.Lock()
		if len(c.subscribers) != 0 {
			t.Error("still subscribed")
		}
		c.mu.Unlock()
	}
}

// TestSubscribers has a device that subscribed, one that did not and one that a
// connected to itself: only the first gets what is new.
func TestSubscribers(t *testing.T) {
	adapters, chips := room(t, 4)
	a, b, c, d := adapters[0], adapters[1], adapters[2], adapters[3]
	news := &Characteristic{UUID: charA, Flags: Notify}
	if err := a.AddService(serviceA, news); err != nil {
		t.Fatal(err)
	}
	for _, one := range []*Adapter{a, d} {
		if err := one.Advertise(Advertisement{}); err != nil {
			t.Fatal(err)
		}
	}
	connect := func(from, to *Adapter) *Device {
		device, err := from.Connect(within(t, 5*time.Second), to.HCI.Address())
		if err != nil {
			t.Fatal(err)
		}
		return device
	}
	find := func(device *Device) *RemoteCharacteristic {
		found, err := device.Characteristic(serviceA, charA)
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	connect(a, d)
	first := connect(b, a)
	if err := a.HCI.LESetAdvertiseEnable(true); err != nil { // it stopped for the first
		t.Fatal(err)
	}
	second := connect(c, a)
	got, other := make(chan string, 10), make(chan string, 10)
	if err := find(first).Subscribe(func(v []byte) { got <- string(v) }); err != nil {
		t.Fatal(err)
	}
	find(second)
	heard := make(chan []byte, 10)
	chips[0].air.Lock()
	for _, chip := range chips[2:] {
		chip.tap = func(p []byte) { heard <- slices.Clone(p) }
	}
	chips[0].air.Unlock()
	for _, value := range []string{"one", "two"} {
		if err := news.Set([]byte(value)); err != nil || receive(t, got) != value {
			t.Errorf("%s: %v", value, err)
		}
	}
	if len(heard) != 0 {
		t.Errorf("a device that did not subscribe hears % x", <-heard)
	}
	chips[0].air.Lock()
	for _, chip := range chips[2:] {
		chip.tap = nil
	}
	chips[0].air.Unlock()

	// the first leaves while another device stays, and nothing is sent for it any more
	if err := find(second).Subscribe(func(v []byte) { other <- string(v) }); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); ; time.Sleep(time.Millisecond) {
		news.mu.Lock()
		left := len(news.subscribers)
		news.mu.Unlock()
		if left == 1 {
			break
		}
		if time.Since(start) > 5*time.Second {
			t.Fatalf("%d subscribe", left)
		}
	}
	if err := news.Set([]byte("three")); err != nil || receive(t, other) != "three" || len(got) != 0 {
		t.Errorf("after the first left: %v", err)
	}
	// it comes back, and has to subscribe again
	find(connect(b, a))
	if err := news.Set([]byte("four")); err != nil || receive(t, other) != "four" || len(got) != 0 {
		t.Errorf("after it came back: %v", err)
	}
}

// TestWriteCommand sends writes that are not acknowledged, which arrive in order.
func TestWriteCommand(t *testing.T) {
	a, b, _, _ := pair(t)
	written := make(chan []byte, 100)
	c := &Characteristic{UUID: charA, Flags: WriteCommand, OnWrite: func(v []byte) error { written <- v; return nil }}
	if err := errors.Join(a.AddService(serviceA, c), a.Advertise(Advertisement{})); err != nil {
		t.Fatal(err)
	}
	d, err := b.Connect(within(t, 5*time.Second), a.HCI.Address())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	r, err := d.Characteristic(serviceA, charA)
	if err != nil {
		t.Fatal(err)
	}
	for i := range cap(written) {
		if err := r.Write(bytes.Repeat([]byte{byte(i)}, 1+i)); err != nil {
			t.Fatal(err)
		}
	}
	for i := range cap(written) {
		if v := receive(t, written); !bytes.Equal(v, bytes.Repeat([]byte{byte(i)}, 1+i)) {
			t.Fatalf("write %d: % x", i, v)
		}
	}
}

func TestConnectTimeout(t *testing.T) {
	a, b, _, _ := pair(t)
	to := a.HCI.Address()
	if _, err := b.Connect(within(t, 20*time.Millisecond), to); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if err := a.Advertise(Advertisement{}); err != nil {
		t.Fatal(err)
	}
	d, err := b.Connect(within(t, 5*time.Second), to)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestFilter sends what package hci does not answer, or panics on.
func TestFilter(t *testing.T) {
	a, b, _, cb := pair(t)
	c := &Characteristic{UUID: charA, Flags: Notify}
	if err := a.AddService(serviceA, c); err != nil {
		t.Fatal(err)
	}
	if err := a.Advertise(Advertisement{}); err != nil {
		t.Fatal(err)
	}
	d, err := b.Connect(within(t, 5*time.Second), a.HCI.Address())
	if err != nil {
		t.Fatal(err)
	}
	var cccd uint16
	for h := range a.chars {
		cccd = h
	}
	id := serviceA.BytesLittleEndian()
	find := append([]byte{hci.OpFindByTypeReq, 1, 0, 0xff, 0xff, 0x00, 0x28}, id[:]...)
	service := a.services[1]
	le := binary.LittleEndian
	answers := make(chan []byte, 1)
	cb.air.Lock()
	cb.tap = func(p []byte) { answers <- slices.Clone(p[4:]) }
	cb.air.Unlock()
	for _, tt := range []struct{ send, want []byte }{
		{find, le.AppendUint16(le.AppendUint16([]byte{hci.OpFindByTypeResponse}, service.StartHandle), service.EndHandle)},
		{find[:9], []byte{hci.OpError, hci.OpFindByTypeReq, 1, 0, 0x0a}},
		{le.AppendUint16([]byte{hci.OpWriteReq}, cccd), []byte{hci.OpError, hci.OpWriteReq, byte(cccd), 0, 0x0d}},
		{[]byte{hci.OpPrepWriteReq, 1, 0, 0, 0}, []byte{hci.OpError, hci.OpPrepWriteReq, 0, 0, 0x06}},
		{[]byte{hci.OpHandleInd, 9, 0, 1}, []byte{hci.OpHandleCNF}},
	} {
		if err := b.HCI.SendACLPacket(d.conn, hci.CIDATT, tt.send); err != nil {
			t.Fatal(err)
		}
		if got := receive(t, answers); !bytes.Equal(got, tt.want) {
			t.Errorf("% x: answer % x, want % x", tt.send, got, tt.want)
		}
	}
}
