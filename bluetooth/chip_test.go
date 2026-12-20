package bluetooth

import (
	"bufio"
	"bytes"
	"io"
	"strings"
	"sync"
	"testing"

	"tinygo.org/x/bluetooth/ble"
)

var testHCD = []byte{
	0x4c, 0xfc, 7, 0, 0x10, 0x21, 0, 'a', 'b', 'c',
	0x4c, 0xfc, 5, 3, 0x10, 0x21, 0, 'd',
	0x4e, 0xfc, 4, 0xff, 0xff, 0xff, 0xff,
}

func TestParseHCD(t *testing.T) {
	r, err := parseHCD(testHCD)
	if err != nil || len(r) != 3 || r[1].op != 0xfc4c || !bytes.Equal(r[1].params, []byte{3, 0x10, 0x21, 0, 'd'}) || r[2].op != opLaunch {
		t.Fatalf("%v, %v", r, err)
	}
	for n := range testHCD {
		if _, err := parseHCD(testHCD[:n]); err == nil {
			t.Errorf("the first %d bytes are accepted", n)
		}
	}
	if _, err := parseHCD(append(testHCD, testHCD...)); err == nil {
		t.Error("records after the launch are accepted")
	}
}

func TestBringUp(t *testing.T) {
	ours, own := ble.MAC{1, 2, 3, 4, 5, 6}, ble.MAC{9, 8, 7, 6, 5, 4}
	for _, tt := range []struct {
		name      string
		firmware  []byte
		has, want ble.MAC
		chip      string
		resets    int
	}{
		{"ROM", nil, defaultAddress, ours, "BCM4345C0, version 3.1.25 build 0", 1},
		{"firmware", testHCD, defaultAddress, ours, "BCM4345C0, version 3.1.25 build 4", 2},
		{"own address", nil, own, own, "BCM4345C0, version 3.1.25 build 0", 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newChip(t, &sync.Mutex{})
			c.address = tt.has
			a, err := c.open(Config{Firmware: tt.firmware, Address: ours})
			if err != nil {
				t.Fatal(err)
			}
			c.air.Lock()
			defer c.air.Unlock()
			if a.Chip != tt.chip || c.address != tt.want || a.HCI.Address().MAC != tt.want || c.resets != tt.resets || c.baud != fullBaud {
				t.Errorf("chip %q, address %v, %d resets, %d baud", a.Chip, c.address, c.resets, c.baud)
			}
			if tt.firmware != nil && string(c.patch) != "abcd" {
				t.Errorf("downloaded %q", c.patch)
			}
		})
	}
}

func TestBadFirmware(t *testing.T) {
	c := newChip(t, &sync.Mutex{})
	if _, err := c.open(Config{Firmware: []byte("<html>")}); err == nil || !strings.Contains(err.Error(), ".hcd") {
		t.Fatal(err)
	}
}

func TestReadPacket(t *testing.T) {
	packets := [][]byte{
		{4, 0x0e, 4, 1, 3, 0x0c, 0},
		append([]byte{2, 0x40, 0x20, 0x2c, 0x01}, make([]byte, 300)...),
		{3, 0x40, 0, 2, 8, 9},
		{4, 0xff, 0},
	}
	stream := append([]byte{0, 0xfe}, bytes.Join(packets, nil)...) // noise first
	r := bufio.NewReader(bytes.NewReader(append(stream, 4, 0x0e, 4, 1)))
	for _, want := range packets {
		if p, err := readPacket(r); err != nil || !bytes.Equal(p, want) {
			t.Fatalf("got % x, %v; want % x", p, err, want)
		}
	}
	if _, err := readPacket(r); err != io.ErrUnexpectedEOF {
		t.Errorf("half a packet: %v", err)
	}
}

func TestAssemble(t *testing.T) {
	var seen []string
	tr := newTransport(nil, func(_ uint16, pdu []byte) bool {
		seen = append(seen, string(pdu))
		return string(pdu) == "eat"
	})
	// a whole packet: handle 0x40, then the length and channel of the PDU
	acl := func(flags byte, data ...byte) []byte {
		return append([]byte{2, 0x40, flags, byte(len(data)), 0}, data...)
	}
	for _, tt := range []struct {
		name string
		in   [][]byte
		out  []byte
	}{
		{"whole", [][]byte{acl(0x20, 3, 0, 4, 0, 'o', 'n', 'e')}, acl(0x20, 3, 0, 4, 0, 'o', 'n', 'e')},
		{"pieces", [][]byte{acl(0x20, 3), acl(0x10, 0, 4, 0, 't'), acl(0x10, 'w', 'o')}, acl(0x20, 3, 0, 4, 0, 't', 'w', 'o')},
		{"restart", [][]byte{acl(0x20, 9, 0, 4, 0, 'x'), acl(0x20, 1, 0, 4, 0, 'y')}, acl(0x20, 1, 0, 4, 0, 'y')},
		{"handled", [][]byte{acl(0x20, 3, 0, 4, 0, 'e', 'a'), acl(0x10, 't')}, nil},
		{"too long", [][]byte{acl(0x20, 1, 0, 4, 0, 'a', 'b')}, nil},
		{"too big", [][]byte{acl(0x20, 0, 9, 4, 0, 'a')}, nil},
		{"other channel", [][]byte{acl(0x20, 9, 0, 5, 0, 'x')}, acl(0x20, 9, 0, 5, 0, 'x')},
		{"its continuation", [][]byte{acl(0x10, 'x')}, acl(0x10, 'x')},
	} {
		var out []byte
		for _, p := range tt.in {
			out = tr.assemble(p)
		}
		if !bytes.Equal(out, tt.out) {
			t.Errorf("%s: got % x, want % x", tt.name, out, tt.out)
		}
	}
	if got := strings.Join(seen, " "); got != "one two y eat" {
		t.Errorf("PDUs seen: %s", got)
	}
}
