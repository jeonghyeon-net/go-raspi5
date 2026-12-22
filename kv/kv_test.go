package kv

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
)

// disk is a file whose unsynced sectors reach the medium or not when the
// power fails, after a given number of operations.
type disk struct {
	power  *int // operations left
	now    []byte
	synced []byte
}

var errPower = errors.New("power cut")

func (d *disk) step() error {
	if *d.power--; *d.power < 0 {
		return errPower
	}
	return nil
}

func (d *disk) ReadAt(p []byte, off int64) (int, error) {
	if off >= int64(len(d.now)) {
		return 0, io.EOF
	}
	n := copy(p, d.now[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (d *disk) WriteAt(p []byte, off int64) (int, error) {
	err := d.step()
	if end := int(off) + len(p); end > len(d.now) {
		d.now = append(d.now, make([]byte, end-len(d.now))...)
	}
	copy(d.now[off:], p)
	return len(p), err
}

func (d *disk) Truncate(n int64) error {
	if int(n) < len(d.now) {
		d.now = slices.Clone(d.now[:n])
	}
	return d.step()
}

func (d *disk) Sync() error {
	if err := d.step(); err != nil {
		return err
	}
	d.synced = slices.Clone(d.now)
	return nil
}

// fail returns what a power cut leaves: each sector old or new.
func (d *disk) fail(r *rand.Rand, power *int) *disk {
	const sector = 16
	size := len(d.synced)
	if r.IntN(2) == 0 {
		size = len(d.now)
	}
	b := make([]byte, size)
	for i := 0; i < size; i += sector {
		src := d.synced
		if r.IntN(2) == 0 {
			src = d.now
		}
		if i < len(src) {
			copy(b[i:min(i+sector, size)], src[i:])
		}
	}
	return &disk{power, b, slices.Clone(b)}
}

func content(t *testing.T, db *DB) map[string]string {
	t.Helper()
	m := map[string]string{}
	for k := range db.Keys("") {
		v, err := db.Get(k)
		if err != nil {
			t.Fatalf("Get(%q): %v", k, err)
		}
		m[k] = string(v)
	}
	return m
}

// TestPowerCuts cuts the power at every possible operation of many random
// histories. A change that returned must be there, the interrupted one
// completely or not at all.
func TestPowerCuts(t *testing.T) {
	for seed := range uint64(3000) {
		r := rand.New(rand.NewPCG(seed, 1))
		power := r.IntN(40)
		a, b := &disk{power: &power}, &disk{power: &power}
		want, next := map[string]string{}, map[string]string{}
		for range 6 {
			db, err := Open(a, b)
			for err == nil {
				next = maps.Clone(want)
				var batch Batch
				for range 1 + r.IntN(3) {
					k := fmt.Sprint("key", r.IntN(6))
					if r.IntN(4) == 0 {
						batch.Delete(k)
						delete(next, k)
					} else {
						v := bytes.Repeat([]byte{byte('a' + r.IntN(26))}, r.IntN(90))
						batch.Put(k, v)
						next[k] = string(v)
					}
				}
				if err = db.Write(&batch); err == nil {
					want = next
					if r.IntN(4) == 0 {
						err = db.Compact()
					}
				}
			}
			if !errors.Is(err, errPower) {
				t.Fatalf("seed %d: %v", seed, err)
			}
			power = 1 << 30
			a, b = a.fail(r, &power), b.fail(r, &power)
			db, err = Open(a, b)
			if err != nil {
				t.Fatalf("seed %d: reopening: %v", seed, err)
			}
			got := content(t, db)
			if !maps.Equal(got, want) && !maps.Equal(got, next) {
				t.Fatalf("seed %d: got %v\nwant %v\nor %v", seed, got, want, next)
			}
			want, next = got, got
			a.synced, b.synced = slices.Clone(a.now), slices.Clone(b.now)
			power = r.IntN(40)
		}
	}
}

// small is a file on a disk with little room, which both files share.
type small struct {
	*disk
	room *int
}

var errFull = errors.New("disk full")

func (s *small) WriteAt(p []byte, off int64) (int, error) {
	fits := min(len(p), max(0, len(s.now)+*s.room-int(off)))
	grow := max(0, int(off)+fits-len(s.now))
	n, err := s.disk.WriteAt(p[:fits], off)
	*s.room -= grow
	if err == nil && n < len(p) {
		err = errFull
	}
	return n, err
}

func (s *small) Truncate(n int64) error {
	*s.room += max(0, len(s.now)-int(n))
	return s.disk.Truncate(n)
}

// TestFullDisk checks at every step, also after opening the files again, that
// a change was made if and only if it returned no error.
func TestFullDisk(t *testing.T) {
	full, made := 0, 0
	for seed := range uint64(200) {
		r := rand.New(rand.NewPCG(seed, 2))
		power, room := 1<<30, 200+r.IntN(1500)
		a, b := &small{&disk{power: &power}, &room}, &small{&disk{power: &power}, &room}
		db, err := Open(a, b)
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]string{}
		for range 100 {
			k, v := fmt.Sprint("key", r.IntN(6)), string(bytes.Repeat([]byte{byte('a' + r.IntN(26))}, r.IntN(200)))
			switch err := db.Put(k, []byte(v)); {
			case err == nil:
				want[k] = v
				made++
			case errors.Is(err, errFull):
				full++
			default:
				t.Fatalf("seed %d: %v", seed, err)
			}
			if r.IntN(10) == 0 {
				if err := db.Compact(); err != nil && !errors.Is(err, errFull) {
					t.Fatalf("seed %d: %v", seed, err)
				}
			}
			if r.IntN(10) == 0 {
				if db, err = Open(a, b); err != nil {
					t.Fatalf("seed %d: %v", seed, err)
				}
			}
			if got := content(t, db); !maps.Equal(got, want) {
				t.Fatalf("seed %d: %v, want %v", seed, got, want)
			}
		}
		room += 10_000
		if err := db.Put("room", make([]byte, 1000)); err != nil {
			t.Fatalf("seed %d, with room again: %v", seed, err)
		}
	}
	if full < 1000 || made < 1000 {
		t.Errorf("%d changes made, %d with the disk full", made, full)
	}
}

// A database that cannot be compacted goes on, and does not try each time.
func TestNoRoomToCompact(t *testing.T) {
	power, room := 1<<30, 1<<30
	a, b := &disk{power: &power}, &disk{power: &power}
	idle := &small{b, new(int)}
	db, err := Open(&small{a, &room}, idle)
	if err != nil {
		t.Fatal(err)
	}
	value := make([]byte, 100<<10)
	for i := range 45 {
		value[0] = byte(i)
		if err := db.Put("key", value); err != nil {
			t.Fatal(err)
		}
	}
	if db.tried < 4 || db.tried > 6 {
		t.Errorf("%d compactions tried in 4.5 MB", db.tried-1)
	}
	*idle.room = 1 << 30
	for range 15 {
		if err := db.Put("key", value); err != nil {
			t.Fatal(err)
		}
	}
	if db.size > 2<<20 {
		t.Errorf("a log of %d bytes for one key of %d", db.size, len(value))
	}
}

func openFiles(t testing.TB, dir string) (*DB, [2]*os.File) {
	t.Helper()
	var f [2]*os.File
	for i := range f {
		var err error
		if f[i], err = os.OpenFile(filepath.Join(dir, fmt.Sprint("db", i)), os.O_RDWR|os.O_CREATE, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f[i].Close() })
	}
	db, err := Open(f[0], f[1])
	if err != nil {
		t.Fatal(err)
	}
	return db, f
}

func TestDatabase(t *testing.T) {
	dir := t.TempDir()
	db, _ := openFiles(t, dir)
	if _, err := db.Get("a"); err != ErrNotFound {
		t.Errorf("missing key: %v", err)
	}
	for _, k := range []string{"b/2", "a", "b/1", "", "c"} {
		if err := db.Put(k, []byte("value of "+k)); err != nil {
			t.Fatal(err)
		}
	}
	db.Put("empty", nil)
	db.Delete("c")
	db.Delete("never there")
	if got := slices.Collect(db.Keys("b/")); !slices.Equal(got, []string{"b/1", "b/2"}) {
		t.Errorf("Keys: %q", got)
	}
	want := content(t, db)
	if err := db.Compact(); err != nil {
		t.Fatal(err)
	}
	if got := content(t, db); !maps.Equal(got, want) {
		t.Errorf("after Compact: %q, want %q", got, want)
	}
	db, _ = openFiles(t, dir)
	if got := content(t, db); !maps.Equal(got, want) || len(got) != 5 {
		t.Errorf("reopened: %q, want %q", got, want)
	}
}

func TestAutomaticCompaction(t *testing.T) {
	db, f := openFiles(t, t.TempDir())
	v := make([]byte, 10_000)
	for i := range 1000 {
		v[0] = byte(i)
		if err := db.Put(fmt.Sprint(i%5), v); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range f {
		if s, _ := f.Stat(); s.Size() > 2*compactSize {
			t.Errorf("%d bytes for 5 values of %d", s.Size(), len(v))
		}
	}
}

func TestCorruption(t *testing.T) {
	dir := t.TempDir()
	db, f := openFiles(t, dir)
	for i := range 10 {
		db.Put(fmt.Sprint(i), []byte("some value"))
	}
	f[0].WriteAt([]byte("X"), headerSize+3*frameHeader+30) // in an early frame
	if _, err := Open(f[0], f[1]); err != ErrCorrupt {
		t.Errorf("damaged log: %v", err)
	}
	f[0].WriteAt([]byte("X"), 3)
	if _, err := Open(f[0], f[1]); err != ErrCorrupt {
		t.Errorf("damaged header: %v", err)
	}
}

func TestConcurrent(t *testing.T) {
	db, _ := openFiles(t, t.TempDir())
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			k := fmt.Sprint(g)
			for i := range 50 {
				v := fmt.Sprint(g, i)
				if err := db.Put(k, []byte(v)); err != nil {
					t.Error(err)
				}
				if got, err := db.Get(k); err != nil || string(got) != v {
					t.Errorf("%q, %v; want %q", got, err, v)
				}
				if i%20 == 0 {
					db.Compact()
				}
			}
		})
	}
	wg.Wait()
}

func FuzzOpen(f *testing.F) {
	f.Add([]byte(magic), []byte{})
	f.Fuzz(func(t *testing.T, log, junk []byte) {
		power := 1 << 30
		a, b := &disk{power: &power}, &disk{power: &power, now: junk}
		writeHeader(a, 1)
		a.now = append(a.now, log...)
		if db, err := Open(a, b); err == nil {
			content(t, db)
		}
	})
}
