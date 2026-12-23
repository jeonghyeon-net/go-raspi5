package bluetooth

import (
	"bufio"
	"encoding/binary"
	"io"
	"net"
	"slices"
	"sync"
	"testing"

	"tinygo.org/x/bluetooth/ble"
	"tinygo.org/x/bluetooth/hci"
)

// chip is a model of the BCM4345C0 at the other end of a serial line, with a
// radio that reaches the others in the same air.
type chip struct {
	t    *testing.T
	line net.Conn
	out  chan []byte

	air      *sync.Mutex // guards all chips
	others   []*chip
	address  ble.MAC
	baud     int    // the chip's speed
	hostBaud int    // the Pi's speed
	loading  bool   // between Download Minidriver and Launch RAM
	patch    []byte // what was written to the RAM
	resets   int

	advertising, scanning, dialing bool
	dialed                         ble.MAC
	links                          map[byte]link // by handle
	handles                        byte          // given until now
	data, response                 []byte        // length, then what is advertised
	fragment                       int           // the longest piece of a packet for the host
	tap                            func(pdu []byte)
}

// link is the other end of a connection.
type link struct {
	chip   *chip
	handle byte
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
		baud: bootBaud, fragment: 251, links: map[byte]link{}, handles: 0x3f, data: []byte{0}, response: []byte{0}}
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
	adapters, chips := room(t, 2)
	return adapters[0], adapters[1], chips[0], chips[1]
}

// room returns adapters in reach of each other, called a, b and so on.
func room(t *testing.T, count int) (adapters []*Adapter, chips []*chip) {
	air := &sync.Mutex{}
	for range count {
		chips = append(chips, newChip(t, air))
	}
	for i, c := range chips {
		c.others = slices.Delete(slices.Clone(chips), i, i+1)
	}
	for i, c := range chips {
		n := byte(i + 1)
		a, err := c.open(Config{Name: string('a' + rune(i)), Address: ble.MAC{n, n, n, n, n, n}})
		if err != nil {
			t.Fatal(err)
		}
		adapters = append(adapters, a)
	}
	return adapters, chips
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
			if to, ok := c.links[h[0]]; ok {
				to.chip.receive(to.handle, p, h[1]&0x10 != 0)
				c.event(hci.EventNumCompPkts, 1, h[0], h[1]&0xf, 1, 0)
			}
		} else {
			c.command(binary.LittleEndian.Uint16(h), p)
		}
		c.air.Unlock()
	}
}

// receive passes what the radio hears on in fragments.
func (c *chip) receive(handle byte, p []byte, continues bool) {
	if c.tap != nil {
		c.tap(p)
	}
	flags := byte(0x20)
	if continues {
		flags = 0x10
	}
	for ; len(p) > 0; flags = 0x10 {
		n := min(len(p), c.fragment)
		c.out <- append([]byte{hci.PacketACLData, handle, flags, byte(n), byte(n >> 8)}, p[:n]...)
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
		c.look()
	case 0x200d: // LE Create Connection
		c.dialing, c.dialed = true, ble.MAC(p[6:12])
		c.event(hci.EventCmdStatus, 0, 1, byte(op), byte(op>>8))
		c.look()
	case 0x200e: // LE Create Connection Cancel
		c.done(op, 0)
		if c.dialing {
			c.dialing = false
			c.connected(0x02, 0, 0, ble.MAC{})
		}
	case 0x0406: // Disconnect
		c.event(hci.EventCmdStatus, 0, 1, byte(op), byte(op>>8))
		if to, ok := c.links[p[0]]; ok {
			c.leave(p[0], 0x16)
			to.chip.leave(to.handle, 0x13)
		}
	default:
		c.done(op, 0)
	}
}

func (c *chip) leave(handle, reason byte) {
	delete(c.links, handle)
	c.event(hci.EventDisconnComplete, 0, handle, 0, reason)
}

// look lets c notice what the others advertise.
func (c *chip) look() {
	for _, other := range c.others {
		other.meet()
	}
}

// meet lets the others notice what c advertises.
func (c *chip) meet() {
	for _, other := range c.others {
		if c.advertising {
			c.meets(other)
		}
	}
}

func (c *chip) meets(other *chip) {
	if other.scanning {
		for typ, d := range map[byte][]byte{0: c.data, 4: c.response} {
			e := append([]byte{hci.LEMetaAdvertisingReport, 1, typ, 0}, c.address[:]...)
			e = append(e, d[:1+d[0]]...)
			other.event(hci.EventLEMeta, append(e, 0xc4)...) // -60 dBm
		}
	}
	if other.dialing && other.dialed == c.address {
		other.dialing, c.advertising = false, false
		c.handles++
		other.handles++
		c.links[c.handles], other.links[other.handles] = link{other, other.handles}, link{c, c.handles}
		other.connected(0, 0, other.handles, c.address)
		c.connected(0, 1, c.handles, other.address)
	}
}

func (c *chip) connected(status, role, handle byte, to ble.MAC) {
	e := append([]byte{hci.LEMetaConnComplete, status, handle, 0, role, 0}, to[:]...)
	c.event(hci.EventLEMeta, append(e, 24, 0, 0, 0, 0x90, 1, 0)...)
}
