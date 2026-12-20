package storage

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math/rand"
	"sync"
	"testing"

	"github.com/jeonghyeon-net/go-raspi5/usb"
)

// stick is the device side of the Bulk-Only Transport and a SCSI disk.
type stick struct {
	t      *testing.T
	data   []byte
	block  int
	sense  [3]byte
	queue  [][]byte // what the device sends next; nil is a stall
	csw    []byte
	write  []byte // where the data phase goes
	most   int
	garble bool // the next status is for another command
	resets int
	cdbs   []byte // first byte of each command
}

func (s *stick) Reset() error { s.resets++; s.queue, s.write = nil, nil; return nil }

func (s *stick) fail(key, code, qualifier byte, stall bool) {
	s.sense = [3]byte{key, code, qualifier}
	s.csw[12] = 1
	if stall {
		s.queue = [][]byte{nil}
	}
}

func (s *stick) Write(b []byte) (int, error) {
	if s.write != nil {
		if len(b) != len(s.write) {
			s.t.Errorf("%d bytes of data, want %d", len(b), len(s.write))
		}
		copy(s.write, b)
		s.write = nil
		return len(b), nil
	}
	if len(b) != 31 || string(b[:4]) != "USBC" {
		s.t.Fatalf("bad command block % x", b)
	}
	size, cdb := int(binary.LittleEndian.Uint32(b[8:])), b[15:][:b[14]]
	s.csw = append([]byte("USBS"), make([]byte, 9)...)
	copy(s.csw[4:8], b[4:8])
	s.queue = nil
	s.cdbs = append(s.cdbs, cdb[0])
	span := func(lba, n int) []byte {
		if n*s.block != size || size > s.most || lba+n > len(s.data)/s.block {
			s.t.Errorf("command % x for %d bytes", cdb, size)
		}
		return s.data[lba*s.block:][:n*s.block]
	}
	be := binary.BigEndian
	switch {
	case cdb[0] == 3:
		s.queue = [][]byte{{0: 0x70, 2: s.sense[0], 12: s.sense[1], 13: s.sense[2], 17: 0}}
		s.sense = [3]byte{}
	case s.sense[0] != 0: // until asked for
		s.fail(s.sense[0], s.sense[1], s.sense[2], size > 0)
	case cdb[0] == 0:
	case cdb[0] == 0x12:
		s.queue = [][]byte{append([]byte{7: 0}, "ACME    Stick           1.0 "...)}
	case cdb[0] == 0x25:
		s.queue = [][]byte{be.AppendUint32(be.AppendUint32(nil, uint32(len(s.data)/s.block-1)), uint32(s.block))}
	case cdb[0] == 0x28:
		s.queue = [][]byte{bytes.Clone(span(int(be.Uint32(cdb[2:])), int(be.Uint16(cdb[7:]))))}
	case cdb[0] == 0x2a:
		s.write = span(int(be.Uint32(cdb[2:])), int(be.Uint16(cdb[7:])))
	default:
		s.fail(illegalRequest, 0x20, 0, size > 0)
	}
	if s.garble {
		s.csw[4] ^= 1
		s.garble = false
	}
	s.queue = append(s.queue, s.csw)
	return len(b), nil
}

func (s *stick) Read(p []byte) (int, error) {
	if len(s.queue) == 0 {
		s.t.Fatal("read without data")
	}
	b := s.queue[0]
	s.queue = s.queue[1:]
	if b == nil {
		return 0, usb.ErrStall
	}
	return copy(p, b), nil
}

func newDisk(t *testing.T, size, block int) (*Disk, *stick) {
	s := &stick{t: t, data: make([]byte, size), block: block, most: 8 * block}
	rand.New(rand.NewSource(1)).Read(s.data)
	return &Disk{in: s, out: s, reset: func() error { return nil }, most: s.most, mu: new(sync.Mutex)}, s
}

func TestReadWrite(t *testing.T) {
	for _, block := range []int{512, 4096} {
		d, s := newDisk(t, 64*block, block)
		s.sense = [3]byte{unitAttention, 0x29, 0} // after the reset
		if d.Size() != int64(64*block) {
			t.Fatalf("size %d", d.Size())
		}
		want, r := bytes.Clone(s.data), rand.New(rand.NewSource(2))
		for range 300 {
			off := r.Intn(len(want))
			p := make([]byte, r.Intn(min(len(want)-off, 20*block)+1))
			if r.Intn(2) == 0 {
				r.Read(p)
				copy(want[off:], p)
				if n, err := d.WriteAt(p, int64(off)); n != len(p) || err != nil {
					t.Fatal(n, err)
				}
			} else if n, err := d.ReadAt(p, int64(off)); n != len(p) || err != nil || !bytes.Equal(p, want[off:][:n]) {
				t.Fatal("read", off, n, err)
			}
		}
		if !bytes.Equal(s.data, want) {
			t.Error("disk differs")
		}
		p := make([]byte, 100)
		if n, err := d.ReadAt(p, d.Size()-10); n != 10 || err != io.EOF {
			t.Error("at the end:", n, err)
		}
		if n, err := d.WriteAt(p, d.Size()-10); n != 10 || err != io.ErrShortWrite {
			t.Error("at the end:", n, err)
		}
		if err := d.Sync(); err != nil { // not supported by the stick
			t.Error(err)
		}
		if s.resets != 0 {
			t.Error("the disk was reset")
		}
	}
}

func TestErrors(t *testing.T) {
	d, s := newDisk(t, 8192, 512)
	p := make([]byte, 512)
	s.sense = [3]byte{notReady, 0x3a, 0}
	var sense *Sense
	if _, err := d.ReadAt(p, 0); !errors.As(err, &sense) || sense.Code != 0x3a {
		t.Error("empty reader:", err)
	}
	s.sense = [3]byte{notReady, 4, 1} // becoming ready, then there
	if _, err := d.ReadAt(p, 0); err != nil {
		t.Error(err)
	}
	s.sense = [3]byte{3, 0x11, 0}
	if _, err := d.ReadAt(p, 0); !errors.As(err, &sense) || sense.Key != 3 {
		t.Error("medium error:", err)
	}
	s.sense = [3]byte{unitAttention, 0x28, 0}
	s.data = s.data[:4096] // a smaller card
	if _, err := d.ReadAt(p, 0); !errors.As(err, &sense) || sense.Key != unitAttention {
		t.Error("medium changed:", err)
	}
	if d.Size() != 4096 {
		t.Error("size of the new medium:", d.Size())
	}
	s.garble = true
	if _, err := d.ReadAt(p, 0); !errors.Is(err, errAnswer) || s.resets != 2 {
		t.Error("wrong tag:", err, s.resets)
	}
	if _, err := d.ReadAt(p, 0); err != nil {
		t.Error("after the reset:", err)
	}
}
