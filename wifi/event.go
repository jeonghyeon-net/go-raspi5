package wifi

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"iter"
	"net"
)

// Events of the firmware.
const (
	evSetSSID     = 0
	evDeauth      = 5
	evDeauthInd   = 6
	evDisassoc    = 11
	evDisassocInd = 12
	evLink        = 16
	evScan        = 69

	evKeys = 1 << 16 // our own: the supplicant has agreed on keys
)

type event struct {
	kind, status, reason uint32
	flags                uint16
	data                 []byte
}

// parseEvent reads an event, which comes as an Ethernet frame of Broadcom's
// own type. Network traffic could contain the same, but on another channel.
func parseEvent(frame []byte) (event, bool) {
	const header = 14 + 10 // Ethernet, Broadcom
	be := binary.BigEndian
	if len(frame) < header+48 || be.Uint16(frame[12:]) != 0x886c {
		return event{}, false
	}
	m := frame[header:]
	size := be.Uint32(m[20:])
	if uint64(size) > uint64(len(m)-48) {
		return event{}, false
	}
	return event{
		flags:  be.Uint16(m[2:]),
		kind:   be.Uint32(m[4:]),
		status: be.Uint32(m[8:]),
		reason: be.Uint32(m[12:]),
		data:   bytes.Clone(m[48:][:size]),
	}, true
}

// Security is how a network protects itself.
type Security int

const (
	None Security = iota // open to everyone
	WEP
	WPA        // the first version, or its cipher TKIP only
	WPA2       // with a passphrase; WPA3 may be possible, too
	WPA3       // only
	Enterprise // WPA with user accounts
)

func (s Security) String() string {
	return [...]string{"open", "WEP", "WPA", "WPA2", "WPA3", "WPA Enterprise"}[s]
}

// Network is one access point of a network.
type Network struct {
	SSID     string // the name, empty if hidden
	BSSID    net.HardwareAddr
	Channel  int // 1-14: 2.4 GHz, higher: 5 GHz
	RSSI     int // signal strength in dBm
	Security Security

	ciphers uint32 // 4: AES, and 2: TKIP for broadcasts
}

func (n Network) String() string {
	return fmt.Sprintf("%-32s %v channel %3d %4d dBm %v", n.SSID, n.BSSID, n.Channel, n.RSSI, n.Security)
}

// chanspec is the network's channel, 20 MHz wide, in the firmware's format.
func (n Network) chanspec() uint16 {
	c := 0x1000 | uint16(n.Channel)
	if n.Channel > 14 {
		c |= 0xc000
	}
	return c
}

// parseScan returns the networks in the data of a scan event.
func parseScan(data []byte) iter.Seq[Network] {
	return func(yield func(Network) bool) {
		const fixed = 128
		for b := data[12:]; len(b) >= fixed; {
			le := binary.LittleEndian
			size := int(le.Uint32(b[4:]))
			if size < fixed || size > len(b) {
				return
			}
			record := b[:size]
			b = b[size:]
			n := Network{
				BSSID:   bytes.Clone(record[8:14]),
				SSID:    string(record[19:][:min(record[18], 32)]),
				Channel: controlChannel20(record),
				RSSI:    int(int16(le.Uint16(record[78:]))),
			}
			offset, length := int(le.Uint16(record[116:])), int(le.Uint32(record[120:]))
			if offset > size || length < 0 || length > size-offset {
				return
			}
			private := le.Uint16(record[16:])&0x10 != 0
			n.Security, n.ciphers = parseSecurity(record[offset:][:length], private)
			if !yield(n) {
				return
			}
		}
	}
}

// controlChannel20 returns the main 20 MHz channel of a network, for wider
// ones as their middle and which part (chanspec) if not directly.
func controlChannel20(record []byte) int {
	if record[88] != 0 {
		return int(record[88])
	}
	spec := int(binary.LittleEndian.Uint16(record[72:]))
	parts := 1 << max(spec>>11&7-2, 0)
	return spec&0xff - 2*(parts-1) + 4*(spec>>8&7)
}

// parseSecurity reads the information elements of an access point.
func parseSecurity(elements []byte, private bool) (Security, uint32) {
	security := None
	if private {
		security = WEP
	}
	for e := elements; len(e) >= 2 && len(e) >= 2+int(e[1]); e = e[2+int(e[1]):] {
		body := e[2:][:e[1]]
		switch {
		case e[0] == 221 && bytes.HasPrefix(body, []byte{0, 0x50, 0xf2, 1}) && security < WPA:
			security = WPA
		case e[0] == 48: // RSN
			return parseRSN(body)
		}
	}
	return security, 0
}

// parseRSN reads what WPA2 and WPA3 networks offer: the cipher for broadcasts,
// those for the rest, and the kinds of keys.
func parseRSN(b []byte) (Security, uint32) {
	if len(b) < 6 {
		return Enterprise, 0
	}
	ciphers := uint32(4)
	if b[5] == 2 {
		ciphers |= 2
	}
	b = b[6:]
	list := func() (kinds uint32) {
		if len(b) < 2 {
			return 0
		}
		n := int(binary.LittleEndian.Uint16(b))
		for b = b[2:]; n > 0 && len(b) >= 4; n-- {
			kinds |= 1 << (b[3] & 31)
			b = b[4:]
		}
		return kinds
	}
	pairwise, keys := list(), list()
	switch {
	case pairwise&(1<<4) == 0:
		return WPA, 0
	case keys&(1<<2) != 0:
		return WPA2, ciphers
	case keys&(1<<8) != 0:
		return WPA3, ciphers
	}
	return Enterprise, ciphers
}

var broadcast = [6]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}

// ssidField is a network name as the firmware wants it.
type ssidField struct {
	Size uint32
	Name [32]byte
}

func newSSID(s string) ssidField {
	f := ssidField{Size: uint32(len(s))}
	copy(f.Name[:], s)
	return f
}
