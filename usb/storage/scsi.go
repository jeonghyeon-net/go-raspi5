package storage

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/jeonghyeon-net/go-raspi5/usb"
)

// Sense keys.
const (
	notReady       = 2
	illegalRequest = 5
	unitAttention  = 6
)

// Sense is the reason a disk gives for a failed command (SCSI sense data).
type Sense struct {
	Key, Code, Qualifier uint8
}

func (s *Sense) Error() string {
	text := "command failed"
	switch {
	case s.Code == 0x3a:
		text = "no medium"
	case s.Key == notReady:
		text = "not ready"
	case s.Key == 3:
		text = "medium error"
	case s.Key == 4:
		text = "hardware error"
	case s.Key == illegalRequest:
		text = "request not supported"
	case s.Key == unitAttention:
		text = "medium changed"
	case s.Key == 7:
		text = "write protected"
	}
	return fmt.Sprintf("storage: %s (sense %x/%02x/%02x)", text, s.Key, s.Code, s.Qualifier)
}

// command runs a SCSI command that fills or sends all of data.
func (d *Disk) command(cdb, data []byte, write bool) error {
	var err error
	for range 5 {
		var failed bool
		if failed, err = d.bot(cdb, data, write); err != nil {
			return fmt.Errorf("storage: %w", err)
		}
		if !failed {
			return nil
		}
		b := make([]byte, 18)
		if failed, err = d.bot([]byte{3, 0, 0, 0, 18, 0}, b, false); err != nil || failed { // REQUEST SENSE
			return fmt.Errorf("storage: command %#x failed: %w", cdb[0], errors.Join(err, errAnswer))
		}
		s := &Sense{b[2] & 15, b[12], b[13]}
		if err = s; s.Key != unitAttention || d.blocks > 0 && s.Code == 0x28 {
			break // after other unit attentions, such as a reset, the command is repeated
		}
	}
	return err
}

var errAnswer = errors.New("unexpected answer")

// bot runs one command by the Bulk-Only Transport: a command block, the data
// and a status. It returns whether the disk reports a failure.
func (d *Disk) bot(cdb, data []byte, write bool) (failed bool, err error) {
	d.tag++
	cbw := make([]byte, 31)
	copy(cbw, "USBC")
	binary.LittleEndian.PutUint32(cbw[4:], d.tag)
	binary.LittleEndian.PutUint32(cbw[8:], uint32(len(data)))
	if !write {
		cbw[12] = 0x80
	}
	cbw[13], cbw[14] = d.lun, uint8(len(cdb))
	copy(cbw[15:], cdb)
	defer func() {
		if err != nil && !errors.Is(err, usb.ErrGone) { // get the device back in step
			d.reset()
			d.in.Reset()
			d.out.Reset()
		}
	}()
	if _, err = d.out.Write(cbw); err != nil {
		return false, err
	}
	n := 0
	if write && len(data) > 0 {
		n, err = d.out.Write(data)
	} else if len(data) > 0 {
		n, err = d.in.Read(data)
	}
	if err != nil && !errors.Is(err, usb.ErrStall) { // a stall ends the data early
		return false, err
	}
	csw := make([]byte, 13)
	m, err := d.in.Read(csw)
	if errors.Is(err, usb.ErrStall) {
		m, err = d.in.Read(csw)
	}
	if err != nil {
		return false, err
	}
	status := csw[12]
	if m != 13 || string(csw[:4]) != "USBS" || binary.LittleEndian.Uint32(csw[4:]) != d.tag || status > 1 {
		return false, errAnswer
	}
	if status == 0 && n < len(data) && cdb[0] != 3 { // sense data may be short
		return false, io.ErrUnexpectedEOF
	}
	return status == 1, nil
}
