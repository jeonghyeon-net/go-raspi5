package hdmi

import (
	"encoding/binary"
	"errors"
	"strings"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/internal/mmio"
)

// Monitor is what a monitor says about itself.
type Monitor struct {
	Name          string
	Width, Height int     // its mode, in pixels
	Rate          float64 // frames per second
}

// readEDID asks the monitor for the first block of its EDID, over the cable's
// I2C bus.
func (p *port) readEDID() ([]byte, error) {
	const (
		ddc  = 0x150_8200 // 0x80 apart
		addr = 0x50 << 1
	)
	bus := ddc + p.n*0x80
	p.w.Write(bus+0x50, 1<<6) // four bytes in a data register
	transfer := func(addr, read, n uint32) error {
		p.w.Write(bus, addr)
		p.w.Write(bus+0x24, n)
		p.w.Write(bus+0x28, 1<<7|1<<4|read) // 97.5 kHz
		p.w.Write(bus+0x2c, 1)
		done := mmio.Poll(p.w, bus+0x2c, 2, 2, 50*time.Millisecond)
		status := p.w.Read(bus + 0x2c)
		p.w.Write(bus+0x2c, 0)
		if !done || status&4 != 0 {
			return errors.New("hdmi: the monitor does not send an EDID")
		}
		return nil
	}
	var edid []byte
	for len(edid) < 128 {
		p.w.Write(bus+0x04, uint32(len(edid)))
		if err := transfer(addr, 0, 1); err != nil {
			return nil, err
		}
		if err := transfer(addr|1, 1, 32); err != nil {
			return nil, err
		}
		for i := range uint32(8) {
			edid = binary.LittleEndian.AppendUint32(edid, p.w.Read(bus+0x30+i*4))
		}
	}
	return edid, nil
}

// parseEDID returns the monitor's name and its modes, the preferred one first.
func parseEDID(b []byte) (name string, modes []mode, err error) {
	if len(b) < 128 || string(b[:8]) != "\x00\xff\xff\xff\xff\xff\xff\x00" {
		return "", nil, errors.New("hdmi: no EDID")
	}
	var sum byte
	for _, v := range b[:128] {
		sum += v
	}
	if sum != 0 {
		return "", nil, errors.New("hdmi: EDID checksum is wrong")
	}
	for d := b[54:126]; len(d) > 0; d = d[18:] { // four descriptors
		if clock := int(binary.LittleEndian.Uint16(d)) * 10_000; clock != 0 {
			// the low bits of a value in a byte, the high ones in a shared byte
			v := func(low, high byte, shift, bits int) int {
				return int(low) | int(high)>>shift&(1<<bits-1)<<8
			}
			m := mode{clock: clock}
			m.h.active, m.v.active = v(d[2], d[4], 4, 4), v(d[5], d[7], 4, 4)
			m.h.front, m.h.sync = v(d[8], d[11], 6, 2), v(d[9], d[11], 4, 2)
			m.v.front = int(d[10]>>4) | int(d[11]>>2&3)<<4
			m.v.sync = int(d[10]&15) | int(d[11]&3)<<4
			m.h.back = v(d[3], d[4], 0, 4) - m.h.front - m.h.sync
			m.v.back = v(d[6], d[7], 0, 4) - m.v.front - m.v.sync
			m.h.positive, m.v.positive = d[17]&2 != 0, d[17]&4 != 0
			if d[17]>>7 == 0 && min(m.h.active, m.v.active, m.h.sync, m.v.sync, m.h.back, m.v.back) > 0 { // not interlaced
				modes = append(modes, m)
			}
		} else if d[3] == 0xfc {
			name, _, _ = strings.Cut(string(d[5:18]), "\n")
			name = strings.TrimSpace(name)
		}
	}
	return name, modes, nil
}
