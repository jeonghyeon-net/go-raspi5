package disk

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"unicode/utf16"
)

const sector = 512

// Device is a disk or a part of one: an sd.Card, a USB stick, or an
// io.SectionReader of an image file. One that is an io.WriterAt too can be
// written to, unless it has a method ReadOnly() bool that returns true.
type Device interface {
	io.ReaderAt
	Size() int64
}

// Partition is a part of a Device, and a Device itself.
type Partition struct {
	Number int    // as Linux counts them; 0 is a device without partitions
	Type   string // "0c" in an MBR, a GUID in a GPT
	Name   string // GPT only
	Start  int64  // in bytes

	size int64
	dev  Device
}

func (p *Partition) Size() int64 { return p.size }

// ReadOnly reports whether the device cannot be written to.
func (p *Partition) ReadOnly() bool {
	if d, ok := p.dev.(interface{ ReadOnly() bool }); ok && d.ReadOnly() {
		return true
	}
	_, ok := p.dev.(io.WriterAt)
	return !ok
}

func (p *Partition) ReadAt(b []byte, off int64) (int, error) {
	return io.NewSectionReader(p.dev, p.Start, p.size).ReadAt(b, off)
}

func (p *Partition) WriteAt(b []byte, off int64) (int, error) {
	if p.ReadOnly() {
		return 0, fmt.Errorf("disk: read-only device: %w", fs.ErrPermission)
	} else if off < 0 || off+int64(len(b)) > p.size {
		return 0, fmt.Errorf("disk: write at %d is outside the partition", off)
	}
	return p.dev.(io.WriterAt).WriteAt(b, p.Start+off)
}

// Sync waits until the device has stored what was written, if it has a Sync.
func (p *Partition) Sync() error {
	if d, ok := p.dev.(interface{ Sync() error }); ok {
		return d.Sync()
	}
	return nil
}

// Partitions lists the partitions of a device with an MBR or a GPT. A device
// without either is one partition.
func Partitions(dev Device) ([]*Partition, error) {
	mbr, err := read(dev, 0, sector)
	if err != nil {
		return nil, err
	} else if !hasTable(mbr) {
		return []*Partition{{size: dev.Size(), dev: dev}}, nil
	}
	var parts []*Partition
	for i := range 4 {
		kind, start, size := entry(mbr, i)
		switch kind {
		case 0:
		case 0xee:
			return gpt(dev)
		case 5, 0xf, 0x85:
			logical, err := extended(dev, start)
			if err != nil {
				return nil, err
			}
			parts = append(parts, logical...)
		default:
			parts = append(parts, &Partition{Number: i + 1, Type: fmt.Sprintf("%02x", kind), Start: start, size: size, dev: dev})
		}
	}
	return parts, nil
}

func read(dev Device, off int64, n int) ([]byte, error) {
	b := make([]byte, n)
	if _, err := dev.ReadAt(b, off); err != nil {
		return nil, fmt.Errorf("disk: reading the partition table: %w", err)
	}
	return b, nil
}

// hasTable tells an MBR from the first sector of a file system.
func hasTable(b []byte) bool {
	isFAT := bytes.HasPrefix(b[3:], []byte("EXFAT ")) || bytes.HasPrefix(b[54:], []byte("FAT")) || bytes.HasPrefix(b[82:], []byte("FAT"))
	return b[510] == 0x55 && b[511] == 0xaa && !isFAT
}

func entry(mbr []byte, i int) (kind byte, start, size int64) {
	e := mbr[446+16*i:]
	return e[4], int64(binary.LittleEndian.Uint32(e[8:])) * sector, int64(binary.LittleEndian.Uint32(e[12:])) * sector
}

// extended follows the chain of logical partitions, numbered from 5.
func extended(dev Device, base int64) (parts []*Partition, err error) {
	for at := base; len(parts) < 60; {
		b, err := read(dev, at, sector)
		if err != nil {
			return nil, err
		}
		kind, start, size := entry(b, 0)
		if b[510] != 0x55 || b[511] != 0xaa || kind == 0 {
			break
		}
		parts = append(parts, &Partition{Number: 5 + len(parts), Type: fmt.Sprintf("%02x", kind), Start: at + start, size: size, dev: dev})
		kind, next, _ := entry(b, 1)
		if kind == 0 {
			break
		}
		at = base + next
	}
	return parts, nil
}

func gpt(dev Device) ([]*Partition, error) {
	parts, err := gptAt(dev, sector)
	if err != nil { // use the copy at the end
		if copy, e := gptAt(dev, dev.Size()-sector); e == nil {
			return copy, nil
		}
	}
	return parts, err
}

func gptAt(dev Device, at int64) ([]*Partition, error) {
	le := binary.LittleEndian
	h, err := read(dev, at, sector)
	if err != nil {
		return nil, err
	}
	bad := errors.New("disk: damaged GPT")
	n, size, sum := le.Uint32(h[80:]), le.Uint32(h[84:]), le.Uint32(h[16:])
	clear(h[16:20])
	if string(h[:8]) != "EFI PART" || crc32.ChecksumIEEE(h[:92]) != sum || size < 128 || uint64(n)*uint64(size) > 1<<20 {
		return nil, bad
	}
	table, err := read(dev, int64(le.Uint64(h[72:]))*sector, int(n*size+sector-1)/sector*sector)
	if err != nil {
		return nil, err
	}
	if crc32.ChecksumIEEE(table[:n*size]) != le.Uint32(h[88:]) {
		return nil, bad
	}
	var parts []*Partition
	for i := range int(n) {
		e := table[i*int(size):]
		if [16]byte(e) == [16]byte{} {
			continue
		}
		var name []uint16
		for c := e[56:128]; len(c) > 0 && le.Uint16(c) != 0; c = c[2:] {
			name = append(name, le.Uint16(c))
		}
		first, last := int64(le.Uint64(e[32:])), int64(le.Uint64(e[40:]))
		parts = append(parts, &Partition{
			Number: i + 1,
			Type:   fmt.Sprintf("%08x-%04x-%04x-%x-%x", le.Uint32(e), le.Uint16(e[4:]), le.Uint16(e[6:]), e[8:10], e[10:16]),
			Name:   string(utf16.Decode(name)),
			Start:  first * sector, size: (last - first + 1) * sector, dev: dev,
		})
	}
	return parts, nil
}
