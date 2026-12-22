package disk

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jeonghyeon-net/go-raspi5/internal/fat"
)

// image is a disk in a file, which takes only the space of what is not zero.
type image struct {
	*os.File
	size int64
}

func (i image) Size() int64 { return i.size }

func (i image) WriteAt(p []byte, off int64) (int, error) {
	if len(bytes.Trim(p, "\x00")) == 0 {
		return len(p), nil
	}
	return i.File.WriteAt(p, off)
}

const boot = 64 << 20 // the end of the first partition

// partitioned makes an MBR with one partition, from 1 MiB to boot.
func partitioned(t *testing.T, dev Device) *Partition {
	t.Helper()
	mbr := make([]byte, sector)
	copy(mbr[446:], "\x00\xfe\xff\xff\x0c\xfe\xff\xff\x00\x08\x00\x00\x00\xf8\x01\x00")
	copy(mbr[510:], "\x55\xaa")
	if _, err := dev.(interface {
		WriteAt([]byte, int64) (int, error)
	}).WriteAt(mbr, 0); err != nil {
		t.Fatal(err)
	}
	parts, err := Partitions(dev)
	if err != nil || len(parts) != 1 {
		t.Fatal(parts, err)
	} else if err := Format(parts[0], "BOOT"); err != nil {
		t.Fatal(err)
	}
	return parts[0]
}

func TestAddPartition(t *testing.T) {
	for _, c := range []struct {
		name          string
		size, cluster int64
	}{
		{"128 MiB", 128 << 20, 512}, {"500 MB", 500e6, 4 << 10}, {"2 GB", 2e9, 16 << 10}, {"4 GB", 4e9, 32 << 10},
		{"32 GB", 32e9, 32 << 10}, {"512 GB", 512e9, 32 << 10}, {"1 TB", 1e12, 32 << 10}, {"4 TB", 4e12, 32 << 10},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, err := os.Create(filepath.Join(t.TempDir(), "disk.img"))
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if err := f.Truncate(c.size); err != nil {
				t.Skip(err)
			}
			dev := image{f, c.size}
			first := partitioned(t, dev)
			p, err := AddPartition(dev, "TONES")
			if err != nil {
				t.Fatal(err)
			}
			parts, err := Partitions(dev)
			if err != nil || len(parts) != 2 || *parts[0] != *first || *parts[1] != *p {
				t.Fatalf("%+v, %v", parts, err)
			}
			end := p.Start + p.Size()
			if p.Start != boot || end > min(c.size, 2<<40) || end < min(c.size, 2<<40)-alignment {
				t.Errorf("from %d to %d", p.Start, end)
			}
			free, total, err := open(t, p).Space()
			if err != nil || free != total-c.cluster || total < p.Size()*93/100 {
				t.Errorf("%d of %d free, %v", free, total, err)
			}
			// a file that begins at the last clusters, and goes on at the first
			next := binary.LittleEndian.AppendUint32(nil, uint32(total/c.cluster-10))
			if _, err := p.WriteAt(next, sector+492); err != nil {
				t.Fatal(err)
			}
			d, want := open(t, p), bytes.Repeat([]byte("far"), 1<<20)
			if err := errors.Join(d.MkdirAll("a/b", 0), d.WriteFile("a/b/c", want, 0), d.Close()); err != nil {
				t.Fatal(err)
			}
			if got, err := fs.ReadFile(open(t, p), "a/b/c"); err != nil || !bytes.Equal(got, want) {
				t.Errorf("read %d bytes, %v", len(got), err)
			}
			checkPartitions(t, f.Name())
		})
	}
}

// checkPartitions has the host look at the partitions of an image.
func checkPartitions(t *testing.T, img string) {
	t.Helper()
	if _, err := exec.LookPath("fsck_msdos"); err != nil {
		return
	}
	out, err := exec.Command("hdiutil", "attach", "-nomount", "-readonly", "-imagekey", "diskimage-class=CRawDiskImage", img).Output()
	if err != nil {
		t.Fatal(err)
	}
	disk := strings.Fields(string(out))[0]
	defer exec.Command("hdiutil", "detach", disk).Run()
	for _, part := range []string{"s1", "s2"} {
		out, err := exec.Command("fsck_msdos", "-n", disk+part).CombinedOutput()
		if err != nil || bytes.Contains(out, []byte("?")) {
			t.Errorf("fsck_msdos: %v\n%s", err, out)
		}
	}
}

// limited loses its power after a number of bytes.
type limited struct {
	*memory
	left int
}

func (l *limited) WriteAt(p []byte, off int64) (int, error) {
	n := min(len(p), l.left/sector*sector)
	l.left -= len(p)
	l.memory.WriteAt(p[:n], off)
	if n < len(p) {
		l.left = 0
		return n, errors.New("no power")
	}
	return n, nil
}

func TestAddPartitionPowerCut(t *testing.T) {
	m := &memory{data: bytes.Repeat([]byte{0xa5}, 160<<20)}
	clear(m.data[:sector])
	if err := open(t, partitioned(t, m)).WriteFile("kernel", []byte("boots"), 0); err != nil {
		t.Fatal(err)
	}
	before := bytes.Clone(m.data[:boot])
	for bytes := 0; ; bytes += 100_000 {
		_, err := AddPartition(&limited{m, bytes}, "TONES")
		if err == nil {
			break
		} else if string(m.data[:boot]) != string(before) {
			t.Fatalf("power cut after %d bytes: the disk changed", bytes)
		}
	}
	if !bytes.Equal(m.data[sector:boot], before[sector:]) {
		t.Error("the first partition changed")
	}
	parts, err := Partitions(m)
	if err != nil || len(parts) != 2 {
		t.Fatal(parts, err)
	}
	if list, err := open(t, parts[1]).ReadDir("."); err != nil || len(list) != 0 {
		t.Errorf("new partition has %v, %v", list, err)
	}
	check(t, &memory{data: m.data[boot:]}, "FAT32")
}

func TestAddPartitionRefuses(t *testing.T) {
	fill := func(kind byte) func(m *memory) {
		return func(m *memory) {
			for i := range 4 {
				copy(m.data[446+16*i:], []byte{4: kind, 9: 8, 13: 8})
			}
			copy(m.data[510:], "\x55\xaa")
		}
	}
	for name, prepare := range map[string]func(m *memory){
		"empty":           func(m *memory) {},
		"no table":        func(m *memory) { m.data = format(t, fat.FormatFAT32, 100<<20).data },
		"GPT":             fill(0xee),
		"four partitions": fill(0x0c),
		"full":            func(m *memory) { partitioned(t, m); m.data = m.data[:boot+alignment-1] },
		"nearly full":     func(m *memory) { partitioned(t, m); m.data = m.data[:boot+alignment] },
		"read-only":       func(m *memory) { partitioned(t, m); m.readOnly = true },
	} {
		m := &memory{data: make([]byte, 100<<20)}
		prepare(m)
		before := bytes.Clone(m.data)
		if p, err := AddPartition(m, "TONES"); err == nil {
			t.Errorf("%s: added %+v", name, p)
		} else if !bytes.Equal(m.data, before) {
			t.Errorf("%s: changed the disk", name)
		}
	}
}
