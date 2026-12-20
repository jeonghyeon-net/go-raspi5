package bluetooth

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"tinygo.org/x/bluetooth/ble"
	"tinygo.org/x/bluetooth/hci"
)

const (
	bootBaud = 115200
	fullBaud = 3_000_000

	opReset        = hci.OGFHostCtl<<10 | hci.OCFReset
	opReadName     = hci.OGFHostCtl<<10 | 0x14
	opReadVersion  = hci.OGFInfoParam<<10 | hci.OCFReadLocalVersion
	opWriteAddress = hci.OGFVendor<<10 | 0x01
	opSetBaud      = hci.OGFVendor<<10 | 0x18
	opDownload     = hci.OGFVendor<<10 | 0x2e
	opLaunch       = hci.OGFVendor<<10 | 0x4e
)

// defaultAddress is that of every chip whose own has not been set.
var defaultAddress = ble.MAC{0xac, 0x1f, 0x00, 0xc0, 0x45, 0x43}

// port is the serial line to the chip.
type port interface {
	io.ReadWriter
	SetBaud(baud int) error
}

// command runs an HCI command and returns what follows its status.
func (a *Adapter) command(op uint16, params ...byte) ([]byte, error) {
	resp := make([]byte, 255)
	status, n, err := a.HCI.Command(op, params, resp)
	if err == nil && status != 0 {
		err = fmt.Errorf("status %#02x", status)
	}
	if err != nil {
		return nil, fmt.Errorf("bluetooth: command %#04x: %w", op, err)
	}
	return resp[:n], nil
}

// start brings the chip up from its reset: firmware, full speed, address.
func (a *Adapter) start(p port, cfg Config) error {
	if err := p.SetBaud(bootBaud); err != nil {
		return err
	}
	if _, err := a.command(opReset); err != nil {
		return err
	}
	if err := a.setBaud(p); err != nil {
		return err
	}
	if len(cfg.Firmware) > 0 {
		if err := a.download(cfg.Firmware); err != nil {
			return err
		}
		// the new firmware starts like the chip did
		if err := p.SetBaud(bootBaud); err != nil {
			return err
		}
		if _, err := a.command(opReset); err != nil {
			return err
		}
		if err := a.setBaud(p); err != nil {
			return err
		}
	}

	name, err := a.command(opReadName)
	if err != nil {
		return err
	}
	v, err := a.command(opReadVersion)
	if err != nil {
		return err
	}
	if len(v) < 8 {
		return errors.New("bluetooth: the chip has no version")
	}
	n, _, _ := strings.Cut(string(name), "\x00")
	rev, sub := binary.LittleEndian.Uint16(v[1:]), binary.LittleEndian.Uint16(v[6:])
	a.Chip = fmt.Sprintf("%s, version %d.%d.%d build %d", n, sub>>13, sub>>8&0x1f, sub&0xff, rev&0xfff)

	if err := a.HCI.ReadBdAddr(); err != nil {
		return fmt.Errorf("bluetooth: address: %w", err)
	}
	if a.HCI.Address().MAC == defaultAddress && cfg.Address != (ble.MAC{}) {
		if _, err := a.command(opWriteAddress, cfg.Address[:]...); err != nil {
			return err
		}
		if err := a.HCI.ReadBdAddr(); err != nil {
			return fmt.Errorf("bluetooth: address: %w", err)
		}
	}
	return nil
}

func (a *Adapter) setBaud(p port) error {
	if _, err := a.command(opSetBaud, binary.LittleEndian.AppendUint32([]byte{0, 0}, fullBaud)...); err != nil {
		return err
	}
	return p.SetBaud(fullBaud)
}

// download sends the firmware, a list of vendor commands that write the
// chip's memory and then start what was written.
func (a *Adapter) download(hcd []byte) error {
	records, err := parseHCD(hcd)
	if err != nil {
		return err
	}
	if _, err := a.command(opDownload); err != nil {
		return err
	}
	time.Sleep(50 * time.Millisecond)
	for _, r := range records {
		if _, err := a.command(r.op, r.params...); err != nil {
			return err
		}
	}
	time.Sleep(250 * time.Millisecond)
	return nil
}

type record struct {
	op     uint16
	params []byte
}

// parseHCD splits an .hcd file into its commands: opcode, length, parameters.
func parseHCD(b []byte) (records []record, err error) {
	for len(b) >= 3 && len(b) >= 3+int(b[2]) {
		n := 3 + int(b[2])
		records = append(records, record{binary.LittleEndian.Uint16(b), b[3:n]})
		b = b[n:]
	}
	launch := func(r record) bool { return r.op == opLaunch }
	if len(b) > 0 || slices.IndexFunc(records, launch) != len(records)-1 || len(records) == 0 {
		return nil, errors.New("bluetooth: the firmware is damaged or not an .hcd file")
	}
	return records, nil
}
