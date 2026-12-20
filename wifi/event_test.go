package wifi

import (
	"bytes"
	"slices"
	"testing"
)

// rsn returns the body of an RSN element with one AES cipher, the cipher for
// broadcasts and the kinds of keys.
func rsn(group byte, keys ...byte) []byte {
	b := []byte{1, 0, 0, 0xf, 0xac, group, 1, 0, 0, 0xf, 0xac, 4, byte(len(keys)), 0}
	for _, k := range keys {
		b = append(b, 0, 0xf, 0xac, k)
	}
	return append(b, 0, 0)
}

// record returns what the firmware tells about an access point.
func record(ssid string, channel byte, rssi int, elements []byte) []byte {
	b := make([]byte, 128)
	le.PutUint32(b, 109)
	le.PutUint32(b[4:], uint32(len(b)+len(elements)))
	copy(b[8:], []byte{2, 0, 0, 0, 0, byte(len(ssid))})
	if elements != nil {
		b[16] = 0x10
	}
	b[18] = byte(len(ssid))
	copy(b[19:], ssid)
	le.PutUint16(b[78:], uint16(rssi))
	b[88] = channel
	le.PutUint16(b[116:], uint16(len(b)))
	le.PutUint32(b[120:], uint32(len(elements)))
	return append(b, elements...)
}

func TestParseEvent(t *testing.T) {
	frame := eventFrame(evLink, 1, 2, 3, []byte("data"))
	e, ok := parseEvent(append(frame, 0, 0)) // padded
	if !ok || e.kind != evLink || e.status != 1 || e.reason != 2 || e.flags != 3 || string(e.data) != "data" {
		t.Errorf("%+v, %v", e, ok)
	}
	for n := range len(frame) {
		if _, ok := parseEvent(frame[:n]); ok {
			t.Errorf("accepted %d of %d bytes", n, len(frame))
		}
	}
	frame[12] = 8
	if _, ok := parseEvent(frame); ok {
		t.Error("accepted an IP packet")
	}
}

func TestParseScan(t *testing.T) {
	mixed := append([]byte{221, 6, 0, 0x50, 0xf2, 1, 1, 0, 48, 24}, rsn(2, 8, 2)...)
	data := slices.Concat(make([]byte, 12), record("one", 1, -50, nil), record("two", 149, -60, mixed))
	got := slices.Collect(parseScan(data))
	if len(got) != 2 {
		t.Fatalf("%d networks", len(got))
	}
	if n := got[0]; n.SSID != "one" || n.Channel != 1 || n.RSSI != -50 || n.Security != None || n.chanspec() != 0x1001 {
		t.Errorf("%+v", n)
	}
	if n := got[1]; n.SSID != "two" || n.Security != WPA2 || n.ciphers != 6 || n.chanspec() != 0xd095 || !bytes.Equal(n.BSSID, []byte{2, 0, 0, 0, 0, 3}) {
		t.Errorf("%+v", n)
	}
	for n := 12; n < len(data); n++ { // whatever a radio sends, no panic
		_ = slices.Collect(parseScan(data[:n]))
	}
	for i := 12; i < len(data); i++ {
		broken := bytes.Clone(data)
		broken[i] ^= 0xff
		_ = slices.Collect(parseScan(broken))
	}
}

func TestParseSecurity(t *testing.T) {
	for _, tt := range []struct {
		elements []byte
		private  bool
		want     Security
		ciphers  uint32
	}{
		{nil, false, None, 0},
		{nil, true, WEP, 0},
		{[]byte{221, 4, 0, 0x50, 0xf2, 1}, true, WPA, 0},
		{[]byte{221, 4, 0, 0x50, 0xf2, 4}, false, None, 0}, // quality of service
		{append([]byte{48, 20}, rsn(4, 2)...), true, WPA2, 4},
		{append([]byte{48, 20}, rsn(2, 2)...), true, WPA2, 6},
		{append([]byte{48, 20}, rsn(4, 8)...), true, WPA3, 4},
		{append([]byte{48, 24}, rsn(4, 2, 8)...), true, WPA2, 4},
		{append([]byte{48, 20}, rsn(4, 1)...), true, Enterprise, 4},
		{[]byte{48, 20, 1, 0, 0, 0xf, 0xac, 2, 1, 0, 0, 0xf, 0xac, 2, 1, 0, 0, 0xf, 0xac, 2, 0, 0}, true, WPA, 0},
		{[]byte{48, 2, 1, 0}, true, Enterprise, 0},
		{[]byte{48, 20, 1, 0}, true, WEP, 0}, // cut off
	} {
		got, ciphers := parseSecurity(tt.elements, tt.private)
		if got != tt.want || ciphers != tt.ciphers {
			t.Errorf("% x: %v, %d, want %v, %d", tt.elements, got, ciphers, tt.want, tt.ciphers)
		}
	}
}

func TestChannel(t *testing.T) {
	for _, tt := range []struct {
		main byte
		spec uint16
		want int
	}{
		{6, 0xffff, 6},
		{0, 0x1001, 1},
		{0, 0x1803, 1}, // 1 and 5
		{0, 0x1903, 5},
		{0, 0xd095, 149},
		{0, 0xe02a, 36}, // 36 to 48
		{0, 0xe32a, 48},
		{0, 0xe832, 36}, // 36 to 64
	} {
		b := record("", tt.main, 0, nil)
		le.PutUint16(b[72:], tt.spec)
		if got := controlChannel20(b); got != tt.want {
			t.Errorf("%d, %#x: %d, want %d", tt.main, tt.spec, got, tt.want)
		}
	}
}
