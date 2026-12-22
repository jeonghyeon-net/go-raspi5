package disk

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/jeonghyeon-net/go-raspi5/internal/fat"
)

// alignment suits the memory of SD cards, which they erase in big blocks.
const alignment = 4 << 20

// Format makes an empty FAT32 file system on dev, which may be a Partition.
// Everything on it is lost. The label has up to 11 characters, which other
// systems expect to be capital letters, digits or spaces.
//
// It writes 8 bytes for each 32 KiB: 128 MiB for 512 GiB.
func Format(dev Device, label string) error {
	p, ok := dev.(*Partition)
	if !ok {
		p = &Partition{size: dev.Size(), dev: dev}
	}
	c := newCache(p)
	err := new(fat.Formatter).Format(c, sector, int(p.size/sector), fat.FormatParams{
		Label: label, Align: alignment / sector, Hidden: int(p.Start / sector),
	})
	if err = errors.Join(err, c.sync()); err != nil {
		return fmt.Errorf("disk: formatting: %w", err)
	}
	return nil
}

// AddPartition adds a partition with an empty FAT32 file system to an MBR. It
// takes the space behind the other partitions, up to the 2 TiB that an MBR can
// describe. The table changes last: if the power fails before, the disk is as
// it was.
func AddPartition(dev Device, label string) (*Partition, error) {
	mbr, err := read(dev, 0, sector)
	if err != nil {
		return nil, err
	} else if !hasTable(mbr) {
		return nil, errors.New("disk: no MBR")
	}
	p, end := &Partition{Type: "0c", dev: dev}, int64(1)
	for i := range 4 {
		switch kind, start, size := entry(mbr, i); kind {
		case 0:
			if p.Number == 0 {
				p.Number = i + 1
			}
		case 0xee:
			return nil, errors.New("disk: cannot add a partition to a GPT")
		default:
			end = max(end, start+size)
		}
	}
	if p.Number == 0 {
		return nil, errors.New("disk: the MBR has four partitions already")
	}
	p.Start = (end + alignment - 1) / alignment * alignment
	p.size = min(dev.Size(), 1<<32*sector)/alignment*alignment - p.Start
	if p.size <= 0 {
		return nil, errors.New("disk: no space behind the partitions")
	}
	if err := Format(p, label); err != nil {
		return nil, err
	}
	e := mbr[446+16*(p.Number-1):]
	copy(e, "\x00\xfe\xff\xff\x0c\xfe\xff\xff") // not bootable, FAT32, no cylinders
	binary.LittleEndian.PutUint32(e[8:], uint32(p.Start/sector))
	binary.LittleEndian.PutUint32(e[12:], uint32(p.size/sector))
	if _, err := dev.(io.WriterAt).WriteAt(mbr, 0); err != nil {
		return nil, fmt.Errorf("disk: writing the partition table: %w", err)
	}
	return p, p.Sync()
}
