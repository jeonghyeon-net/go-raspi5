package disk

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"maps"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/internal/fat"
)

// memory is a device that counts its transfers and can fail.
type memory struct {
	data          []byte
	reads, writes int
	readOnly      bool
	err           error
	bad           int64 // offset that cannot be read
}

func (m *memory) Size() int64    { return int64(len(m.data)) }
func (m *memory) ReadOnly() bool { return m.readOnly }

func (m *memory) ReadAt(p []byte, off int64) (int, error) {
	if m.reads++; m.err != nil {
		return 0, m.err
	} else if m.bad > 0 && off <= m.bad && m.bad < off+int64(len(p)) {
		return 0, errors.New("bad sector")
	}
	return bytes.NewReader(m.data).ReadAt(p, off)
}

func (m *memory) WriteAt(p []byte, off int64) (int, error) {
	if m.writes++; m.err != nil {
		return 0, m.err
	} else if m.readOnly {
		panic("write to a read-only device")
	}
	return copy(m.data[off:], p), nil
}

type blocks struct{ *memory }

func (b blocks) ReadBlocks(p []byte, n int64) (int, error)  { return b.ReadAt(p, n*512) }
func (b blocks) WriteBlocks(p []byte, n int64) (int, error) { return b.WriteAt(p, n*512) }
func (b blocks) EraseBlocks(at, n int64) error              { clear(b.data[at*512 : (at+n)*512]); return nil }

var formats = map[string]fat.Format{"FAT16": fat.FormatFAT16, "FAT32": fat.FormatFAT32, "exFAT": fat.FormatExFAT}

func format(t *testing.T, f fat.Format, size int) *memory {
	t.Helper()
	m := &memory{data: make([]byte, size)}
	var fm fat.Formatter
	if err := fm.Format(blocks{m}, 512, size/512, fat.FormatParams{Format: f}); err != nil {
		t.Fatal(err)
	}
	return m
}

func open(t *testing.T, dev Device) *FS {
	t.Helper()
	d, err := Open(dev)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// check has the file system checked by the host's fsck, where there is one.
func check(t *testing.T, m *memory, f string) {
	t.Helper()
	tool := "fsck_msdos"
	if f == "exFAT" {
		tool = "fsck_exfat"
	}
	if _, err := exec.LookPath(tool); err != nil {
		return
	}
	img := filepath.Join(t.TempDir(), "disk.img")
	if err := os.WriteFile(img, m.data, 0o644); err != nil {
		t.Fatal(err)
	}
	if f == "exFAT" { // wants a disk, not a file
		out, err := exec.Command("hdiutil", "attach", "-nomount", "-imagekey", "diskimage-class=CRawDiskImage", img).Output()
		if err != nil {
			t.Fatal(err)
		}
		img = strings.Fields(string(out))[0]
		defer exec.Command("hdiutil", "detach", img).Run()
	}
	out, err := exec.Command(tool, "-n", img).CombinedOutput()
	if err != nil || bytes.Contains(out, []byte("?")) {
		t.Errorf("%s: %v\n%s", tool, err, out)
	}
}

func each(t *testing.T, test func(t *testing.T, name string, m *memory)) {
	for name, f := range formats {
		t.Run(name, func(t *testing.T) {
			m := format(t, f, 48<<20)
			test(t, name, m)
			check(t, m, name)
		})
	}
}

func TestFS(t *testing.T) {
	each(t, func(t *testing.T, _ string, m *memory) {
		d := open(t, m)
		files := map[string]string{
			"a.txt": "hello", "EMPTY": "", "한글 일기장.txt": "가나다", "dir/a+b,c;d=[e].txt": "plus",
			"dir/sub/a rather long name with spaces.tar.gz": strings.Repeat("0123456789", 20000),
			"😀.txt": "emoji", strings.Repeat("길", 200) + ".md": "long",
		}
		for name, data := range files {
			if i := strings.LastIndex(name, "/"); i > 0 {
				if err := d.MkdirAll(name[:i], 0o777); err != nil {
					t.Fatal(err)
				}
			}
			if err := d.WriteFile(name, []byte(data), 0o666); err != nil {
				t.Fatal(err)
			}
		}
		if err := fstest.TestFS(d, slices.Collect(maps.Keys(files))...); err != nil {
			t.Error(err)
		}
		if err := d.Close(); err != nil {
			t.Error(err)
		}
		d = open(t, m)
		for name, data := range files {
			if got, err := fs.ReadFile(d, name); err != nil || string(got) != data {
				t.Errorf("%s: %d bytes, %v", name, len(got), err)
			}
			if i, err := d.Stat(name); err != nil || time.Since(i.ModTime()).Abs() > time.Minute {
				t.Errorf("%s: %v, %v", name, i, err)
			}
		}
	})
}

// TestRandom does the same random things to a file system and to a map, with
// several handles on each file.
func TestRandom(t *testing.T) {
	each(t, func(t *testing.T, _ string, m *memory) {
		rnd := rand.New(rand.NewSource(1))
		d, want := open(t, m), map[string][]byte{}
		for i := range 4000 {
			name := fmt.Sprintf("dir%d/file number %d", rnd.Intn(3), rnd.Intn(12))
			data, exists := want[name]
			fail := func(what string, err error) { t.Helper(); t.Fatalf("step %d: %s %s: %v", i, what, name, err) }
			switch op := rnd.Intn(10); {
			case op < 6: // through two handles
				d.Mkdir(name[:4], 0o777)
				f, err := d.OpenFile(name, os.O_RDWR|os.O_CREATE, 0o666)
				if err != nil {
					fail("open", err)
				}
				g, err := d.OpenFile(strings.ToUpper(name), os.O_RDWR, 0)
				if err != nil {
					fail("open again", err)
				}
				for range 3 {
					p, off := make([]byte, rnd.Intn(40000)), rnd.Intn(len(data)+5000)
					rnd.Read(p)
					if _, err := f.WriteAt(p, int64(off)); err != nil {
						fail("write", err)
					}
					if end := off + len(p); len(p) > 0 && end > len(data) {
						data = append(data, make([]byte, end-len(data))...)
					}
					copy(data[min(off, len(data)):], p)
					if rnd.Intn(3) == 0 {
						n := rnd.Intn(len(data) + 1000)
						if err := g.Truncate(int64(n)); err != nil {
							fail("truncate", err)
						}
						data = append(data, make([]byte, 1000)...)[:n]
					}
					got, err := io.ReadAll(io.NewSectionReader(g, 0, 1<<40))
					if err != nil || !bytes.Equal(got, data) {
						fail("read", fmt.Errorf("%d of %d bytes, %v", len(got), len(data), err))
					}
				}
				if d.Remove(name) == nil {
					fail("remove", errors.New("worked on an open file"))
				}
				if err := errors.Join(f.Close(), g.Close()); err != nil {
					fail("close", err)
				}
				want[name] = data
			case op < 8:
				if err := d.Remove(name); (err == nil) != exists {
					fail("remove", err)
				}
				delete(want, name)
			case exists:
				to := fmt.Sprintf("dir%d/file number %d", rnd.Intn(3), rnd.Intn(12))
				d.Mkdir(to[:4], 0o777)
				if err := d.Rename(name, to); err != nil {
					fail("rename", err)
				}
				delete(want, name)
				want[to] = data
			}
			if i%500 == 0 {
				if err := d.Close(); err != nil {
					t.Fatal(err)
				}
				d = open(t, m)
			}
		}
		got := 0
		fs.WalkDir(d, ".", func(name string, e fs.DirEntry, err error) error {
			if e.IsDir() {
				return err
			}
			got++
			if b, err := fs.ReadFile(d, name); err != nil || !bytes.Equal(b, want[name]) {
				t.Errorf("%s: %d of %d bytes, %v", name, len(b), len(want[name]), err)
			}
			return err
		})
		if got != len(want) {
			t.Errorf("%d files, want %d", got, len(want))
		}
		if err := d.Close(); err != nil {
			t.Error(err)
		}
	})
}

// TestFarClusters has files whose first cluster needs more than 16 bits.
func TestFarClusters(t *testing.T) {
	each(t, func(t *testing.T, _ string, m *memory) {
		d := open(t, m)
		want := bytes.Repeat([]byte("far"), 1<<20)
		if err := errors.Join(
			d.WriteFile("fill", make([]byte, 36<<20), 0o644),
			d.WriteFile("old", want, 0o644),
			d.WriteFile("old", want, 0o644),
			d.Rename("old", "new"),
		); err != nil {
			t.Fatal(err)
		}
		if got, err := fs.ReadFile(open(t, m), "new"); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%d bytes, %v", len(got), err)
		}
	})
}

func TestConcurrent(t *testing.T) {
	each(t, func(t *testing.T, _ string, m *memory) {
		d := open(t, m)
		shared, err := d.Create("shared")
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() {
				data := bytes.Repeat([]byte{byte(i + 1)}, 3000)
				for j := range 50 {
					name := fmt.Sprintf("%d-%d", i, j)
					if err := d.WriteFile(name, data, 0); err != nil {
						t.Error(err)
					}
					if got, err := fs.ReadFile(d, name); err != nil || !bytes.Equal(got, data) {
						t.Errorf("%s: %v", name, err)
					}
					off := int64((j*8 + i) * len(data))
					shared.WriteAt(data, off)
					got := make([]byte, len(data))
					if _, err := shared.ReadAt(got, off); err != nil || !bytes.Equal(got, data) {
						t.Errorf("shared file at %d: %v", off, err)
					}
					if j%2 == 0 {
						if err := d.Remove(name); err != nil {
							t.Error(err)
						}
					}
				}
			})
		}
		wg.Wait()
		if err := errors.Join(shared.Close(), d.Close()); err != nil {
			t.Error(err)
		}
	})
}

func TestErrors(t *testing.T) {
	m := format(t, fat.FormatFAT32, 48<<20)
	d := open(t, m)
	d.MkdirAll("a/b", 0)
	d.WriteFile("a/file", []byte("x"), 0)
	for _, tt := range []struct {
		name string
		err  error
		want error
	}{
		{"missing", errOf(d.Open("none")), fs.ErrNotExist},
		{"missing directory", d.WriteFile("none/x", nil, 0), fs.ErrNotExist},
		{"bad path", d.Mkdir("../x", 0), fs.ErrInvalid},
		{"exists", d.Mkdir("A", 0), fs.ErrExist},
		{"exclusive", errOf(d.OpenFile("a/file", os.O_CREATE|os.O_EXCL|os.O_RDWR, 0)), fs.ErrExist},
		{"into itself", d.Rename("a", "a/b/c"), fs.ErrInvalid},
		{"not empty", d.Remove("a"), fs.ErrPermission},
		{"file as directory", d.MkdirAll("a/file", 0), errNotDir},
		{"write to a directory", errOf(d.Create("a")), errIsDir},
	} {
		if !errors.Is(tt.err, tt.want) {
			t.Errorf("%s: %v", tt.name, tt.err)
		}
	}
	if err := d.Rename("a/file", "a/FILE"); err != nil {
		t.Errorf("changing the case: %v", err)
	}
	f, _ := d.OpenFile("a/file", os.O_RDWR|os.O_APPEND, 0)
	if _, err := f.WriteAt([]byte("xy"), 1<<32-2); !errors.Is(err, errTooLong) {
		t.Errorf("past 4 GiB: %v", err)
	}
	m.err = errors.New("pulled out")
	f.Write([]byte("x"))
	if err := f.Sync(); !errors.Is(err, m.err) {
		t.Errorf("device error: %v", err)
	}
	if _, err := Open(m); !errors.Is(err, m.err) {
		t.Errorf("opening a broken device: %v", err)
	}
	m.err = nil
	if _, err := d.Stat("none"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("an old device error came back: %v", err)
	}
	if _, err := newCache(&Partition{size: m.Size(), dev: m}).ReadBlocks(make([]byte, 512), m.Size()/512); err == nil {
		t.Error("read past the end of the device")
	}
	small := format(t, fat.FormatFAT32, 48<<20)
	binary.LittleEndian.PutUint32(small.data[36:], 1) // sectors per FAT
	if _, err := Open(small); err == nil {
		t.Error("opened a volume whose FAT is too small")
	}
	if _, err := Open(&memory{data: make([]byte, 1<<20)}); err == nil {
		t.Error("opened an empty device")
	}
}

func errOf[T any](_ T, err error) error { return err }

func TestSpace(t *testing.T) {
	each(t, func(t *testing.T, _ string, m *memory) {
		d := open(t, m)
		before, total, err := d.Space()
		if err != nil || before > total || total < 40<<20 {
			t.Fatalf("%d of %d free, %v", before, total, err)
		}
		if err := d.WriteFile("file", make([]byte, 1<<20), 0); err != nil {
			t.Fatal(err)
		}
		after, _, _ := d.Space()
		again, _, err := open(t, m).Space()
		if used := before - after; used < 1<<20 || used > 1<<20+64<<10 || again != after || err != nil {
			t.Errorf("%d bytes used, %d free after opening again, not %d, %v", used, again, after, err)
		}
		if err := d.WriteFile("big", make([]byte, total), 0); !errors.Is(err, errFull) {
			t.Error(err)
		}
		if free, _, err := d.Space(); free != 0 || err != nil {
			t.Errorf("full, but %d free, %v", free, err)
		}
		if _, err := fs.Stat(d, "file"); err != nil {
			t.Error(err)
		}
	})
}

func TestReadOnly(t *testing.T) {
	each(t, func(t *testing.T, _ string, m *memory) {
		d := open(t, m)
		d.WriteFile("file", []byte("data"), 0)
		d.Close()
		m.readOnly = true // panics on a write
		for _, dev := range []Device{m, io.NewSectionReader(bytes.NewReader(m.data), 0, m.Size())} {
			d := open(t, dev)
			if got, err := fs.ReadFile(d, "file"); string(got) != "data" {
				t.Error(err)
			}
			for what, err := range map[string]error{
				"WriteFile": d.WriteFile("file", nil, 0), "Mkdir": d.Mkdir("x", 0),
				"Remove": d.Remove("file"), "Rename": d.Rename("file", "x"),
			} {
				if !errors.Is(err, fs.ErrPermission) {
					t.Errorf("%s: %v", what, err)
				}
			}
			if err := d.Close(); err != nil {
				t.Error(err)
			}
		}
	})
}

func TestPartitions(t *testing.T) {
	le := binary.LittleEndian
	vol := format(t, fat.FormatFAT32, 40<<20)
	d := open(t, vol)
	d.WriteFile("here", nil, 0)
	d.Close()
	entry := func(b []byte, i int, kind byte, start, size uint32) {
		e := b[446+i*16:]
		e[4] = kind
		le.PutUint32(e[8:], start)
		le.PutUint32(e[12:], size)
		b[510], b[511] = 0x55, 0xaa
	}
	volume := uint32(len(vol.data) / 512)

	mbr := &memory{data: make([]byte, 64<<20)}
	entry(mbr.data, 0, 0x83, 64, 64) // Linux, not ours
	entry(mbr.data, 1, 5, 2048, 1<<16)
	entry(mbr.data[2048*512:], 0, 0x83, 64, 64)
	entry(mbr.data[2048*512:], 1, 5, 128, 1<<16)
	entry(mbr.data[2176*512:], 0, 0xc, 64, volume)
	copy(mbr.data[2240*512:], vol.data)

	gpt := &memory{data: make([]byte, 64<<20)}
	entry(gpt.data, 0, 0xee, 1, 1<<17-1)
	table := make([]byte, 128*128)
	copy(table[128:], []byte{0xa2, 0xa0, 0xd0, 0xeb, 0xe5, 0xb9, 0x33, 0x44, 0x87, 0xc0, 0x68, 0xb6, 0xb7, 0x26, 0x99, 0xc7})
	le.PutUint64(table[128+32:], 2048)
	le.PutUint64(table[128+40:], uint64(2048+volume-1))
	copy(table[128+56:], "d\x00a\x00t\x00a\x00")
	copy(gpt.data[2048*512:], vol.data)
	end := len(gpt.data)/512 - 1
	for at, tab := range map[int]int{1: 2, end: end - 32} {
		copy(gpt.data[tab*512:], table)
		h := gpt.data[at*512:]
		copy(h, "EFI PART\x00\x00\x01\x00\x5c\x00\x00\x00")
		le.PutUint64(h[72:], uint64(tab))
		le.PutUint32(h[80:], 128)
		le.PutUint32(h[84:], 128)
		le.PutUint32(h[88:], crc32.ChecksumIEEE(table))
		le.PutUint32(h[16:], crc32.ChecksumIEEE(h[:92]))
	}

	for name, tt := range map[string]struct {
		dev  *memory
		want string
	}{
		"none": {vol, "0   0 41943040"},
		"MBR":  {mbr, "1 83  32768 32768, 5 83  1081344 32768, 6 0c  1146880 41943040"},
		"GPT":  {gpt, "2 ebd0a0a2-b9e5-4433-87c0-68b6b72699c7 data 1048576 41943040"},
	} {
		for range 2 {
			parts, err := Partitions(tt.dev)
			var got []string
			for _, p := range parts {
				got = append(got, fmt.Sprintf("%d %s %s %d %d", p.Number, p.Type, p.Name, p.Start, p.Size()))
			}
			if strings.Join(got, ", ") != tt.want || err != nil {
				t.Errorf("%s: %q, %v", name, got, err)
			}
			if _, err := open(t, tt.dev).Stat("here"); err != nil {
				t.Errorf("%s: %v", name, err)
			}
			if name == "GPT" { // then from the copy at the end
				clear(tt.dev.data[512:1024])
			}
		}
	}
	p := &Partition{Start: 512, size: 1024, dev: gpt}
	if _, err := p.WriteAt(make([]byte, 512), 1024); err == nil {
		t.Error("wrote outside a partition")
	}
	if n, err := p.ReadAt(make([]byte, 1024), 512); n != 512 || err != io.EOF {
		t.Errorf("reading past a partition: %d, %v", n, err)
	}
}

// Long reads and writes use the caller's memory, and no longer than allowed.
func TestLong(t *testing.T) {
	m := format(t, fat.FormatFAT32, 600<<20) // clusters of 4 KB
	d := open(t, m)
	pattern := func(seed byte, size int) []byte {
		p := make([]byte, size)
		for i := range p {
			p[i] = seed + byte(i>>9) + byte(i)
		}
		return p
	}
	var files [2]*File
	for i := range files {
		f, err := d.Create(fmt.Sprint("file", i))
		if err != nil {
			t.Fatal(err)
		}
		files[i] = f
	}
	var want [2][]byte
	for round, size := range []int{700, 100 << 10, 5000, 300<<10 + 1, 1 << 20, 4096, 90 << 10, 64 << 10, 3} { // in turns: in pieces on the disk
		for i, f := range files {
			p := pattern(byte(16*round+i), size)
			want[i] = append(want[i], p...)
			if _, err := f.Write(p); err != nil {
				t.Fatal(err)
			}
			clear(p) // it is the caller's again
		}
	}
	for i, f := range files {
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		for _, d := range []*FS{d, open(t, m)} {
			if got, err := fs.ReadFile(d, f.Name()); err != nil || !bytes.Equal(got, want[i]) {
				t.Errorf("%s is different, %v", f.Name(), err)
			}
			f, _ := d.Open(f.Name())
			for _, off := range []int{1, 512, 70000, 400001} {
				got := bytes.Repeat([]byte{0xee}, 800<<10)
				if _, err := f.(*File).ReadAt(got[:700<<10], int64(off)); err != nil || !bytes.Equal(got[:700<<10], want[i][off:][:700<<10]) {
					t.Errorf("at %d: different, %v", off, err)
				} else if got[700<<10] != 0xee {
					t.Error("wrote behind the caller's memory")
				}
			}
		}
	}

	// one piece on the disk, then a sector that cannot be read
	big := pattern(9, 2<<20)
	if err := errors.Join(d.WriteFile("big", big, 0), d.WriteFile("bad", make([]byte, 1<<20), 0)); err != nil {
		t.Fatal(err)
	}
	m.reads, m.writes = 0, 0
	if err := d.WriteFile("big", big, 0); err != nil {
		t.Fatal(err)
	}
	t.Logf("2 MiB: %d writes, %d reads", m.writes, m.reads)
	if m.writes > 30 {
		t.Error("too many writes")
	}
	at := bytes.Index(m.data, big)
	m.bad = int64(at + len(big))
	if got := make([]byte, 3<<20); at < 0 {
		t.Error("not in one piece")
	} else if f, err := open(t, m).Open("big"); err != nil {
		t.Error(err)
	} else if n, err := f.Read(got); n != len(big) || err != nil || !bytes.Equal(got[:n], big) {
		t.Errorf("%d bytes, %v", n, err)
	}
}

// TestTransfers shows what the cache is for.
func TestTransfers(t *testing.T) {
	m := format(t, fat.FormatFAT32, 48<<20) // clusters of one sector
	d := open(t, m)
	data := make([]byte, 8<<20)
	m.reads, m.writes = 0, 0
	if err := d.WriteFile("big", data, 0); err != nil {
		t.Fatal(err)
	}
	writes := m.writes
	m.reads = 0
	if _, err := fs.ReadFile(d, "big"); err != nil {
		t.Fatal(err)
	}
	t.Logf("8 MiB in 512 byte clusters: %d writes, %d reads", writes, m.reads)
	if writes > 1500 || m.reads > 200 {
		t.Error("too many transfers")
	}
}
