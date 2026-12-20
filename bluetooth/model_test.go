package bluetooth

import (
	"bufio"
	"encoding/binary"
	"io"
	"net"
	"sync"
	"testing"

	"tinygo.org/x/bluetooth/ble"
	"tinygo.org/x/bluetooth/hci"
)

// chip is a model of the BCM4345C0 at the other end of a serial line, with a
// radio that reaches one other chip.
type chip struct {
	t    *testing.T
	line net.Conn
	out  chan []byte

	air      *sync.Mutex // guards both chips
	peer     *chip
	address  ble.MAC
	baud     int    // the chip's speed
	hostBaud int    // the Pi's speed
	loading  bool   // between Download Minidriver and Launch RAM
	patch    []byte // what was written to the RAM
	resets   int

	advertising, scanning, dialing, conn bool
	data, response                       []byte // length, then what is advertised
	fragment                             int    // the longest piece of a packet for the host
	tap                                  func(pdu []byte)
}

// serial is the Pi's end of the line.
type serial struct {
	net.Conn
	c *chip
}

func (s serial) SetBaud(baud int) error {
	s.c.air.Lock()
	defer s.c.air.Unlock()
	s.c.hostBaud = baud
	return nil
}

func newChip(t *testing.T, air *sync.Mutex) *chip {
	c := &chip{t: t, out: make(chan []byte, 1000), air: air, address: defaultAddress,
		baud: bootBaud, fragment: 251, data: []byte{0}, response: []byte{0}}
	return c
}

// open runs the driver on the chip.
func (c *chip) open(cfg Config) (*Adapter, error) {
	pi, line := net.Pipe()
	c.line = line
	c.t.Cleanup(func() { line.Close() })
	go c.run()
	go func() {
		for p := range c.out {
			line.Write(p)
		}
	}()
	return newAdapter(serial{pi, c}, cfg)
}

// pair returns two adapters in reach of each other.
func pair(t *testing.T) (a, b *Adapter, ca, cb *chip) {
	air := &sync.Mutex{}
	ca, cb = newChip(t, air), newChip(t, air)
	ca.peer, cb.peer = cb, ca
	a, err := ca.open(Config{Name: "a", Address: ble.MAC{1, 1, 1, 1, 1, 1}})
	if err != nil {
		t.Fatal(err)
	}
	b, err = cb.open(Config{Name: "b", Address: ble.MAC{2, 2, 2, 2, 2, 2}})
	if err != nil {
		t.Fatal(err)
	}
	return a, b, ca, cb
}

func (c *chip) run() {
	r := bufio.NewReader(c.line)
	for {
		typ, err := r.ReadByte()
		if err != nil {
			return
		}
		h := make([]byte, 3)
		if typ == hci.PacketACLData {
			h = make([]byte, 4)
		}
		io.ReadFull(r, h)
		n := int(h[2])
		if typ == hci.PacketACLData {
			n = int(binary.LittleEndian.Uint16(h[2:]))
		}
		p := make([]byte, n)
		if _, err := io.ReadFull(r, p); err != nil {
			return
		}
		c.air.Lock()
		if c.baud != c.hostBaud {
			c.t.Errorf("the Pi sends at %d baud, the chip listens at %d", c.hostBaud, c.baud)
		}
		if typ == hci.PacketACLData {
			if c.conn {
				c.peer.receive(p, h[1]&0x10 != 0)
				c.event(hci.EventNumCompPkts, 1, h[0], h[1]&0xf, 1, 0)
			}
		} else {
			c.command(binary.LittleEndian.Uint16(h), p)
		}
		c.air.Unlock()
	}
}

// receive passes what the radio hears on in fragments.
func (c *chip) receive(p []byte, continues bool) {
	if c.tap != nil {
		c.tap(p)
	}
	flags := byte(0x20)
	if continues {
		flags = 0x10
	}
	for ; len(p) > 0; flags = 0x10 {
		n := min(len(p), c.fragment)
		c.out <- append([]byte{hci.PacketACLData, 0x40, flags, byte(n), byte(n >> 8)}, p[:n]...)
		p = p[n:]
	}
}

func (c *chip) event(code byte, p ...byte) {
	c.out <- append([]byte{hci.PacketEvent, code, byte(len(p))}, p...)
}

func (c *chip) done(op uint16, p ...byte) {
	c.event(hci.EventCmdComplete, append([]byte{1, byte(op), byte(op >> 8)}, p...)...)
}

func (c *chip) command(op uint16, p []byte) {
	switch op {
	case opReset:
		c.resets++
		c.done(op, 0)
	case opSetBaud:
		c.done(op, 0) // still at the old speed
		c.baud = int(binary.LittleEndian.Uint32(p[2:]))
	case opDownload:
		c.loading = true
		c.done(op, 0)
	case 0xfc4c: // Write RAM: address, data
		if !c.loading {
			c.done(op, 0x0c)
			return
		}
		c.patch = append(c.patch, p[4:]...)
		c.done(op, 0)
	case opLaunch:
		c.loading, c.baud = false, bootBaud
		c.done(op, 0)
	case opWriteAddress:
		copy(c.address[:], p)
		c.done(op, 0)
	case opReadName:
		name := make([]byte, 249)
		copy(name[1:], "BCM4345C0")
		c.done(op, name...)
	case opReadVersion:
		c.done(op, 0, 9, byte(len(c.patch)), 0, 9, 15, 0, 0x19, 0x61)
	case 0x1009: // Read BD_ADDR
		c.done(op, append([]byte{0}, c.address[:]...)...)
	case 0x2002: // LE Read Buffer Size
		c.done(op, 0, 251, 0, 3)
	case 0x2008:
		c.data = p
		c.done(op, 0)
	case 0x2009:
		c.response = p
		c.done(op, 0)
	case opAdvertise:
		c.advertising = p[0] == 1
		c.done(op, 0)
		c.meet()
	case opScan:
		c.scanning = p[0] == 1
		c.done(op, 0)
		c.peer.meet()
	case 0x200d: // LE Create Connection
		c.dialing = true
		c.event(hci.EventCmdStatus, 0, 1, byte(op), byte(op>>8))
		c.peer.meet()
	case 0x200e: // LE Create Connection Cancel
		c.done(op, 0)
		if c.dialing {
			c.dialing = false
			c.connected(0x02, 0)
		}
	case 0x0406: // Disconnect
		c.event(hci.EventCmdStatus, 0, 1, byte(op), byte(op>>8))
		for x, reason := range map[*chip]byte{c: 0x16, c.peer: 0x13} {
			x.conn = false
			x.event(hci.EventDisconnComplete, 0, 0x40, 0, reason)
		}
	default:
		c.done(op, 0)
	}
}

// meet lets the peer notice what c advertises.
func (c *chip) meet() {
	if !c.advertising {
		return
	}
	if c.peer.scanning {
		for typ, d := range map[byte][]byte{0: c.data, 4: c.response} {
			e := append([]byte{hci.LEMetaAdvertisingReport, 1, typ, 0}, c.address[:]...)
			e = append(e, d[:1+d[0]]...)
			c.peer.event(hci.EventLEMeta, append(e, 0xc4)...) // -60 dBm
		}
	}
	if c.peer.dialing {
		c.peer.dialing, c.advertising = false, false
		c.peer.connected(0, 0)
		c.connected(0, 1)
	}
}

func (c *chip) connected(status, role byte) {
	c.conn = status == 0
	e := append([]byte{hci.LEMetaConnComplete, status, 0x40, 0, role, 0}, c.peer.address[:]...)
	c.event(hci.EventLEMeta, append(e, 24, 0, 0, 0, 0x90, 1, 0)...)
}
