package bluetooth

import (
	"bufio"
	"encoding/binary"
	"io"
	"time"

	"tinygo.org/x/bluetooth/hci"
)

// transport cuts the bytes from the chip into packets (H4 framing) and hands
// them to package hci, which polls.
type transport struct {
	port io.ReadWriter
	// att sees every request or other PDU of the attribute protocol first and
	// returns true for those that hci must not see.
	att  func(conn uint16, pdu []byte) bool
	rx   chan []byte
	next []byte            // the packet Buffered announced
	wake chan struct{}     // receives after a packet came
	part map[uint16][]byte // by connection: the beginning of a PDU
}

func newTransport(port io.ReadWriter, att func(uint16, []byte) bool) *transport {
	return &transport{port: port, att: att, rx: make(chan []byte, 64),
		wake: make(chan struct{}, 1), part: map[uint16][]byte{}}
}

// receive runs until the port fails.
func (t *transport) receive() {
	defer close(t.wake)
	r := bufio.NewReader(t.port)
	for {
		p, err := readPacket(r)
		if err != nil {
			return
		}
		if p[0] == hci.PacketACLData {
			if p = t.assemble(p); p == nil {
				continue
			}
		}
		t.rx <- p // when hci falls behind, flow control stops the chip
		select {
		case t.wake <- struct{}{}:
		default:
		}
	}
}

// readPacket reads one packet, its type byte included.
func readPacket(r *bufio.Reader) ([]byte, error) {
	for {
		typ, err := r.ReadByte()
		if err != nil {
			return nil, err
		}
		header := map[byte]int{hci.PacketACLData: 4, hci.PacketSynchronousData: 3, hci.PacketEvent: 2}[typ]
		if header == 0 {
			continue // noise
		}
		p := make([]byte, 1+header, 64)
		p[0] = typ
		if _, err := io.ReadFull(r, p[1:]); err != nil {
			return nil, err
		}
		n := int(p[header])
		if typ == hci.PacketACLData {
			n = int(binary.LittleEndian.Uint16(p[3:]))
		}
		p = append(p, make([]byte, n)...)
		if _, err := io.ReadFull(r, p[1+header:]); err != nil {
			return nil, err
		}
		return p, nil
	}
}

// assemble joins the fragments of attribute protocol PDUs and shows each to
// att. It returns the packet for hci, or nil.
func (t *transport) assemble(p []byte) []byte {
	const l2cap, pdu = 5, 9 // offsets: length and channel, payload
	flags := binary.LittleEndian.Uint16(p[1:])
	conn := flags & 0xfff
	if flags>>12&3 == 1 { // continues
		first, ok := t.part[conn]
		if !ok {
			return p // another protocol's
		}
		p = append(first, p[l2cap:]...)
		binary.LittleEndian.PutUint16(p[3:], uint16(len(p)-l2cap))
	}
	delete(t.part, conn)
	if len(p) < pdu {
		t.part[conn] = p
		return nil
	}
	if binary.LittleEndian.Uint16(p[7:]) != hci.CIDATT {
		return p
	}
	switch n := pdu + int(binary.LittleEndian.Uint16(p[l2cap:])); {
	case n > hci.MaxPacketSize || len(p) > n || n == pdu:
		return nil // invalid
	case len(p) < n:
		t.part[conn] = p
		return nil
	}
	if t.att(conn, p[pdu:]) {
		return nil
	}
	return p
}

// The methods of hci.Transport. hci calls them one at a time.

func (t *transport) StartRead() {}
func (t *transport) EndRead()   {}

func (t *transport) Buffered() int {
	if t.next == nil {
		select {
		case t.next = <-t.rx:
		default:
			time.Sleep(20 * time.Microsecond) // hci polls without a pause
		}
	}
	return len(t.next)
}

func (t *transport) Read(p []byte) (int, error) {
	n := copy(p, t.next)
	t.next = nil
	return n, nil
}

func (t *transport) Write(p []byte) (int, error) { return t.port.Write(p) }
