// Package kv is a small key/value database that survives power cuts.
//
// Every change is appended to a log and synced before the call returns. An
// index of the keys is kept in memory, the values stay in the file. When more
// than half of the log is outdated, the live part is copied to the second
// file, which then takes over; if there is no room for that, the log goes on
// where it is. The files can be anything that implements File, such as two files
// of package disk or two *os.File.
//
// A change that returns an error was not made. Later ones may succeed, for
// example when the disk is not full any more.
package kv

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"iter"
	"math"
	"slices"
	"strings"
	"sync"
)

// File is the storage the database needs.
type File interface {
	io.ReaderAt
	io.WriterAt
	Truncate(size int64) error
	Sync() error
}

var (
	ErrNotFound = errors.New("kv: key not found")
	ErrCorrupt  = errors.New("kv: database is corrupt")
)

// A file is a header followed by frames:
//
//	header  magic, generation (8 bytes), checksum of both (4 bytes)
//	frame   payload length, checksum of generation and payload (4 bytes each), payload
//	payload for each change: key length, value length + 1 or 0 to delete, key, value
//
// The file with the higher generation is the current one. The generation in
// the checksums keeps leftovers of older logs from being taken for frames.
const (
	magic       = "raspi5kv"
	headerSize  = 20
	frameHeader = 8
	compactSize = 1 << 20 // logs smaller than this are left alone
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// DB is an open database. Its methods may be called from any goroutine.
type DB struct {
	write sync.Mutex // serialises changes
	err   error      // of a failed repair: what is on the disk is unknown
	idle  File
	gen   uint64
	tried uint64 // the generation of the last compaction, also of a failed one
	wait  int64  // size of the log at which the next one is worth a try
	size  int64  // end of the log
	live  int64  // bytes of it that hold current values

	mu    sync.RWMutex // guards the fields below
	file  File
	index map[string]value
}

type value struct {
	off int64
	n   int
}

// Open opens the database in files a and b, or creates it if both are empty.
func Open(a, b File) (*DB, error) {
	ga, err := readHeader(a)
	if err != nil {
		return nil, err
	}
	gb, err := readHeader(b)
	if err != nil {
		return nil, err
	}
	if gb > ga {
		a, b, ga = b, a, gb
	}
	db := &DB{file: a, idle: b, gen: ga, size: headerSize, index: map[string]value{}}
	if ga != 0 {
		return db, db.load()
	}
	for _, f := range []File{a, b} { // new, unless there is a log without a header
		if n, err := f.ReadAt(make([]byte, 1), headerSize); n > 0 {
			return nil, ErrCorrupt
		} else if err != nil && err != io.EOF {
			return nil, fmt.Errorf("kv: %w", err)
		}
	}
	db.gen = 1
	return db, writeHeader(a, db.gen)
}

func readHeader(f File) (gen uint64, err error) {
	var h [headerSize]byte
	if _, err := f.ReadAt(h[:], 0); err != nil && err != io.EOF {
		return 0, fmt.Errorf("kv: %w", err)
	}
	if string(h[:8]) != magic || crc32.Checksum(h[:16], castagnoli) != binary.LittleEndian.Uint32(h[16:]) {
		return 0, nil
	}
	return binary.LittleEndian.Uint64(h[8:]), nil
}

func writeHeader(f File, gen uint64) error {
	h := binary.LittleEndian.AppendUint64([]byte(magic), gen)
	h = binary.LittleEndian.AppendUint32(h, crc32.Checksum(h, castagnoli))
	if _, err := f.WriteAt(h, 0); err != nil {
		return fmt.Errorf("kv: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("kv: %w", err)
	}
	return nil
}

// load reads the log. Only its last frame can be incomplete, from a power cut
// before it was synced: it is dropped.
func (db *DB) load() error {
	r := bufio.NewReaderSize(io.NewSectionReader(db.file, headerSize, math.MaxInt64-headerSize), 1<<16)
	var buf bytes.Buffer
	for {
		payload, err := readFrame(r, db.gen, &buf)
		if err == errFrame {
			if payload, err = readFrame(r, db.gen, &buf); err == nil && len(payload) > 0 {
				return ErrCorrupt // something valid follows: not the end
			}
			err = io.EOF
		}
		if err == io.EOF {
			if err := db.file.Truncate(db.size); err != nil {
				return fmt.Errorf("kv: %w", err)
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("kv: %w", err)
		}
		if err := db.apply(payload, len(payload)); err != nil {
			return err
		}
	}
}

var errFrame = errors.New("kv: bad frame")

// readFrame returns the next payload, in buf.
func readFrame(r *bufio.Reader, gen uint64, buf *bytes.Buffer) ([]byte, error) {
	var h [frameHeader]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		if err == io.ErrUnexpectedEOF {
			err = io.EOF
		}
		return nil, err
	}
	n := binary.LittleEndian.Uint32(h[:])
	// grow as data arrives: the length of a torn frame can be anything
	buf.Reset()
	if _, err := buf.ReadFrom(io.LimitReader(r, int64(n))); err != nil {
		return nil, err
	}
	payload := buf.Bytes()
	if n == 0 || len(payload) < int(n) || checksum(gen, payload) != binary.LittleEndian.Uint32(h[4:]) {
		return nil, errFrame
	}
	return payload, nil
}

func checksum(gen uint64, payload ...[]byte) uint32 {
	sum := crc32.Checksum(binary.LittleEndian.AppendUint64(nil, gen), castagnoli)
	for _, p := range payload {
		for part := range slices.Chunk(p, 1<<16) { // a core can do nothing else during Update
			sum = crc32.Update(sum, castagnoli, part)
		}
	}
	return sum
}

// apply updates the index with the frame at the end of the log. Its payload has
// size bytes; the last value may be missing in payload.
func (db *DB) apply(payload []byte, size int) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	base := db.size + frameHeader
	for p := 0; p < len(payload); {
		k, a := binary.Uvarint(payload[p:])
		if a <= 0 {
			return ErrCorrupt
		}
		v, b := binary.Uvarint(payload[p+a:])
		p += a + max(b, 0)
		if rest := uint64(size - p); b <= 0 || k > rest || v > rest-k+1 {
			return ErrCorrupt
		}
		key := string(payload[p : p+int(k)])
		p += int(k)
		if old, ok := db.index[key]; ok {
			db.live -= int64(len(key) + old.n)
			delete(db.index, key)
		}
		if v > 0 {
			db.index[key] = value{base + int64(p), int(v - 1)}
			db.live += int64(len(key)) + int64(v-1)
			p += int(v - 1)
		}
	}
	db.size = base + int64(size)
	return nil
}

// Get returns the value of key, or ErrNotFound.
func (db *DB) Get(key string) ([]byte, error) {
	db.mu.RLock()
	defer db.mu.RUnlock()
	v, ok := db.index[key]
	if !ok {
		return nil, ErrNotFound
	}
	b := make([]byte, v.n)
	if n, err := db.file.ReadAt(b, v.off); n < len(b) {
		return nil, fmt.Errorf("kv: %w", err)
	}
	return b, nil
}

// Keys returns the keys that start with prefix, in order.
func (db *DB) Keys(prefix string) iter.Seq[string] {
	db.mu.RLock()
	defer db.mu.RUnlock()
	var keys []string
	for k := range db.index {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return slices.Values(keys)
}

// Put stores value under key.
func (db *DB) Put(key string, value []byte) error {
	var b Batch
	b.add(key, uint64(len(value))+1)
	return db.change(b.frame, value)
}

// Delete removes key. Removing a key that does not exist is not an error.
func (db *DB) Delete(key string) error {
	var b Batch
	b.Delete(key)
	return db.Write(&b)
}

// Batch collects changes that Write makes together: after a power cut the
// database has either all of them or none.
type Batch struct{ frame []byte }

func (b *Batch) add(key string, n uint64) {
	if b.frame == nil {
		b.frame = make([]byte, frameHeader)
	}
	b.frame = binary.AppendUvarint(b.frame, uint64(len(key)))
	b.frame = binary.AppendUvarint(b.frame, n)
	b.frame = append(b.frame, key...)
}

// Put stores value under key when the batch is written.
func (b *Batch) Put(key string, value []byte) {
	b.add(key, uint64(len(value))+1)
	b.frame = append(b.frame, value...)
}

// Delete removes key when the batch is written.
func (b *Batch) Delete(key string) { b.add(key, 0) }

// Write makes the changes of b, which can be used again afterwards.
func (db *DB) Write(b *Batch) error { return db.change(b.frame, nil) }

// change adds a frame to the log, which ends with last. That is not copied
// first: it can be long.
func (db *DB) change(frame, last []byte) error {
	db.write.Lock()
	defer db.write.Unlock()
	if db.err != nil || len(frame) == 0 {
		return db.err
	}
	size := int64(len(frame) + len(last))
	if size-frameHeader > math.MaxUint32 {
		return errors.New("kv: batch too large")
	}
	err := db.append(frame, last)
	if err != nil && db.err == nil && db.size-db.live > size && db.compact() == nil {
		err = db.append(frame, last) // the disk may have been full
	}
	if err == nil && db.size > max(compactSize, db.wait) && db.live < db.size/2 && db.compact() != nil {
		db.wait = db.size + compactSize
	}
	return err
}

func (db *DB) append(frame, last []byte) error {
	err := writeFrame(db.file, db.size, db.gen, frame, last)
	if err == nil {
		if err = db.file.Sync(); err == nil {
			return db.apply(frame[frameHeader:], len(frame)-frameHeader+len(last))
		}
		err = fmt.Errorf("kv: %w", err)
	}
	db.err = cut(db.file, db.size)
	return err
}

// cut removes what a failed write may have left after the first size bytes. The
// next time that the database is opened it could count.
func cut(f File, size int64) error {
	if err := errors.Join(f.Truncate(size), f.Sync()); err != nil {
		return fmt.Errorf("kv: after a failed write: %w", err)
	}
	return nil
}

func writeFrame(f File, off int64, gen uint64, frame, last []byte) error {
	payload := frame[frameHeader:]
	binary.LittleEndian.PutUint32(frame, uint32(len(payload)+len(last)))
	binary.LittleEndian.PutUint32(frame[4:], checksum(gen, payload, last))
	_, err := f.WriteAt(frame, off)
	if err == nil && len(last) > 0 {
		_, err = f.WriteAt(last, off+int64(len(frame)))
	}
	if err != nil {
		return fmt.Errorf("kv: %w", err)
	}
	return nil
}

// Compact drops outdated values from the file. Write does it when it is worth
// the time.
func (db *DB) Compact() error {
	db.write.Lock()
	defer db.write.Unlock()
	if db.err != nil {
		return db.err
	}
	return db.compact()
}

// compact copies the live values to the idle file, which becomes the current
// one, or is empty after an error.
func (db *DB) compact() error {
	db.tried = max(db.tried, db.gen) + 1
	next := &DB{file: db.idle, gen: db.tried, size: headerSize, index: make(map[string]value, len(db.index))}
	if err := db.copyTo(next); err != nil {
		db.err = cut(db.idle, 0)
		return err
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	db.idle, db.file = db.file, next.file
	db.gen, db.size, db.live, db.index = next.gen, next.size, next.live, next.index
	db.wait = 0
	return nil
}

// copyTo writes the live values to next. The header, written last, makes it
// valid.
func (db *DB) copyTo(next *DB) error {
	if err := next.file.Truncate(0); err != nil {
		return fmt.Errorf("kv: %w", err)
	}
	var b Batch
	flush := func() error {
		if len(b.frame) == 0 {
			return nil
		}
		if err := writeFrame(next.file, next.size, next.gen, b.frame, nil); err != nil {
			return err
		}
		err := next.apply(b.frame[frameHeader:], len(b.frame)-frameHeader)
		b.frame = b.frame[:frameHeader]
		return err
	}
	for k := range db.Keys("") {
		v := db.index[k]
		b.add(k, uint64(v.n)+1)
		b.frame = slices.Grow(b.frame, v.n)[:len(b.frame)+v.n]
		if n, err := db.file.ReadAt(b.frame[len(b.frame)-v.n:], v.off); n < v.n {
			return fmt.Errorf("kv: %w", err)
		}
		if len(b.frame) > 1<<16 {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	if len(b.frame) > frameHeader {
		if err := flush(); err != nil {
			return err
		}
	}
	if err := next.file.Sync(); err != nil {
		return fmt.Errorf("kv: %w", err)
	}
	return writeHeader(next.file, next.gen)
}
