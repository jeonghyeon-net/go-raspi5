// Package storage reads and writes USB sticks and disks. Importing it makes
// them appear in usb.Device.Functions, as a *Disk for each medium.
package storage

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/usb"
)

func init() { usb.Register(8, open) }

// Disk is a block device. Offsets and lengths need not be multiples of its
// block size, but are faster if they are.
type Disk struct {
	*usb.Interface
	Vendor, Model string

	in, out pipe
	reset   func() error // of the device's side
	lun     uint8
	most    int // bytes per command
	settle  time.Duration

	mu     *sync.Mutex // shared by the disks of one device
	tag    uint32
	block  int
	blocks int64
}

// pipe is a *usb.Endpoint.
type pipe interface {
	io.ReadWriter
	Reset() error
}

func open(i *usb.Interface) ([]any, error) {
	if i.Protocol != 0x50 { // Bulk-Only Transport; disks with UAS offer both
		return nil, nil
	}
	first := Disk{Interface: i, mu: new(sync.Mutex), most: 120 << 10, settle: 250 * time.Millisecond}
	if i.Device.Speed >= usb.Super {
		first.most = 256 << 10
	}
	for _, e := range i.Endpoints {
		if e.Type == usb.Bulk {
			e.Timeout = 30 * time.Second
			if e.Address&usb.In != 0 {
				first.in = e
			} else {
				first.out = e
			}
		}
	}
	if first.in == nil || first.out == nil {
		return nil, errors.New("storage: no endpoints")
	}
	first.reset = func() error {
		_, err := i.Device.Control(usb.Class|usb.ToInterface, 0xff, 0, uint16(i.Number), nil)
		return err
	}
	var last [1]byte // a device with one medium may refuse the question
	i.Device.Control(usb.In|usb.Class|usb.ToInterface, 0xfe, 0, uint16(i.Number), last[:])
	var disks []any
	var errs error
	for lun := range last[0]&15 + 1 {
		d := first
		d.lun = lun
		b := make([]byte, 36)
		if err := d.command([]byte{0x12, 0, 0, 0, 36, 0}, b, false); err != nil { // INQUIRY
			errs = errors.Join(errs, err)
			continue
		}
		if b[0]&0x1f != 0 { // not a disk
			continue
		}
		d.Vendor, d.Model = strings.TrimSpace(string(b[8:16])), strings.TrimSpace(string(b[16:32]))
		d.ready() // a card reader may be empty; ReadAt and WriteAt tell
		disks = append(disks, &d)
	}
	return disks, errs
}

// ready waits until the disk runs and reads its size.
func (d *Disk) ready() error {
	var err error
	for range 40 {
		err = d.command([]byte{5: 0}, nil, false) // TEST UNIT READY
		var s *Sense
		if !errors.As(err, &s) || s.Key != notReady || s.Code != 4 { // becoming ready
			break
		}
		time.Sleep(d.settle)
	}
	if err != nil {
		return err
	}
	b := make([]byte, 32)
	if err := d.command([]byte{0: 0x25, 9: 0}, b[:8], false); err != nil { // READ CAPACITY(10)
		return err
	}
	last, size := uint64(binary.BigEndian.Uint32(b)), binary.BigEndian.Uint32(b[4:])
	if last == 0xffffffff {
		if err := d.command([]byte{0: 0x9e, 1: 0x10, 13: 32, 15: 0}, b, false); err != nil { // READ CAPACITY(16)
			return err
		}
		last, size = binary.BigEndian.Uint64(b), binary.BigEndian.Uint32(b[8:])
	}
	if size < 512 || size > 4096 || size&(size-1) != 0 || last >= 1<<50 {
		return fmt.Errorf("storage: bad capacity: %d blocks of %d bytes", last+1, size)
	}
	d.block, d.blocks = int(size), int64(last)+1
	return nil
}

// prepare finds the disk's size if it is not known, say for a card that was
// put in later.
func (d *Disk) prepare() error {
	if d.blocks > 0 {
		return nil
	}
	return d.ready()
}

// Size returns the capacity in bytes, 0 without a medium.
func (d *Disk) Size() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.prepare()
	return d.blocks * int64(d.block)
}

// ReadAt implements io.ReaderAt.
func (d *Disk) ReadAt(p []byte, off int64) (int, error) { return d.each(p, off, false) }

// WriteAt implements io.WriterAt.
func (d *Disk) WriteAt(p []byte, off int64) (int, error) { return d.each(p, off, true) }

// Sync makes the disk write out its cache.
func (d *Disk) Sync() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	err := d.command([]byte{0: 0x35, 9: 0}, nil, false) // SYNCHRONIZE CACHE
	if s := (*Sense)(nil); errors.As(err, &s) && s.Key == illegalRequest {
		return nil // the disk has none
	}
	return err
}

// each splits a transfer into commands.
func (d *Disk) each(p []byte, off int64, write bool) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.prepare(); err != nil {
		return 0, err
	}
	if off < 0 {
		return 0, errors.New("storage: negative offset")
	}
	size, short := d.blocks*int64(d.block), error(nil)
	if left := max(size-off, 0); int64(len(p)) > left {
		p, short = p[:left], io.EOF
		if write {
			short = io.ErrShortWrite
		}
	}
	for done := 0; done < len(p); {
		rest, at := p[done:], off+int64(done)
		lba, skip := at/int64(d.block), int(at%int64(d.block))
		if skip == 0 && len(rest) >= d.block {
			n := min(len(rest)/d.block*d.block, d.most)
			if err := d.transfer(rest[:n], lba, write); err != nil {
				return done, err
			}
			done += n
			continue
		}
		b := make([]byte, d.block) // part of a block
		if err := d.transfer(b, lba, false); err != nil {
			return done, err
		}
		if !write {
			done += copy(rest, b[skip:])
			continue
		}
		n := copy(b[skip:], rest)
		if err := d.transfer(b, lba, true); err != nil {
			return done, err
		}
		done += n
	}
	return len(p), short
}

// transfer reads or writes whole blocks.
func (d *Disk) transfer(b []byte, lba int64, write bool) error {
	cdb, blocks := make([]byte, 16), uint32(len(b)/d.block)
	if lba+int64(blocks) <= 1<<32 {
		cdb = cdb[:10]
		cdb[0] = 0x28 // READ(10)
		binary.BigEndian.PutUint32(cdb[2:], uint32(lba))
		binary.BigEndian.PutUint16(cdb[7:], uint16(blocks))
	} else {
		cdb[0] = 0x88 // READ(16)
		binary.BigEndian.PutUint64(cdb[2:], uint64(lba))
		binary.BigEndian.PutUint32(cdb[10:], blocks)
	}
	if write {
		cdb[0] += 2
	}
	err := d.command(cdb, b, write)
	if s := (*Sense)(nil); errors.As(err, &s) && (s.Key == notReady || s.Key == unitAttention) {
		d.blocks = 0 // another medium
	}
	return err
}
