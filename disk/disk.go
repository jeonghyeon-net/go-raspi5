// Package disk has the files on an SD card or another Device: the FAT and
// exFAT file systems, in a partition of an MBR or a GPT or without one.
//
// An FS is an fs.FS, for fs.WalkDir, fs.ReadFile, http.FS and so on. It also
// has the functions of package os that write, with names as in fs.FS: relative
// to the root, with slashes. Names ignore case.
//
//	fsys, err := disk.Open(card)
//	err = fsys.WriteFile("log/today.txt", data, 0o644)
package disk

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jeonghyeon-net/go-raspi5/internal/fat"
)

var (
	errOpen    = errors.New("file is open")
	errFull    = errors.New("no space left")
	errTooLong = errors.New("file is limited to 4 GiB on FAT")
	errIsDir   = errors.New("is a directory")
	errNotDir  = errors.New("not a directory")
)

// FS is a file system. It and its files may be used from any goroutine.
type FS struct {
	mu       sync.Mutex
	fat      fat.FS
	cache    *cache
	readOnly bool
	maxSize  int64            // of a file
	open     map[string]*node // by path, as stored
}

// node is an open file. All Files with the same path share it.
type node struct {
	fat.File
	path string
	refs int
}

// Open returns the first FAT or exFAT file system on dev. To use another one,
// give it one of dev's Partitions.
func Open(dev Device) (*FS, error) {
	parts, err := Partitions(dev)
	if err != nil {
		return nil, err
	}
	for _, p := range parts {
		d := &FS{cache: newCache(p), readOnly: p.ReadOnly(), maxSize: 1<<32 - 1, open: map[string]*node{}}
		mode := fat.ModeRW
		if d.readOnly {
			mode = fat.ModeRead
		}
		if err := d.fat.Mount(d.cache, sector, mode); err == nil {
			if f, err := d.fat.FormatParams(); err == nil && f.Format == fat.FormatExFAT {
				d.maxSize = 1<<63 - 1
			}
			return d, nil
		} else if d.cache.err != nil {
			return nil, fmt.Errorf("disk: %w", d.cache.err)
		}
	}
	return nil, errors.New("disk: no FAT or exFAT file system")
}

// Sync writes everything that is still in memory to the device.
func (d *FS) Sync() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	var err error
	for _, n := range d.open {
		err = errors.Join(err, n.Sync())
	}
	if !d.readOnly {
		err = errors.Join(err, d.fat.Sync())
	}
	return d.done("sync", ".", err)
}

// Space returns how many bytes are free, and how many there are for files.
func (d *FS) Space() (free, total int64, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	free, total, err = d.fat.Space()
	return free, total, d.error("space", ".", err)
}

// Close ends the use of the file system, after a Sync.
func (d *FS) Close() error {
	err := d.Sync()
	d.mu.Lock()
	defer d.mu.Unlock()
	return errors.Join(err, d.fat.Unmount())
}

// done ends a change: it brings the last writes to the device.
func (d *FS) done(op, name string, err error) error {
	return d.error(op, name, errors.Join(err, d.cache.sync()))
}

// error adds what was done to an error. An error of the device comes first,
// also where the file system went on in spite of it.
func (d *FS) error(op, name string, err error) error {
	if d.cache.err != nil {
		err, d.cache.err = d.cache.err, nil
	}
	if err == nil || err == io.EOF {
		return err
	}
	return &fs.PathError{Op: op, Path: name, Err: err}
}

// info is what a directory knows of a file.
type info struct {
	path string // as stored, with a slash first; "" is the root
	name string
	size int64
	mode fs.FileMode
	time time.Time
}

func (i info) Name() string       { return i.name }
func (i info) Size() int64        { return i.size }
func (i info) Mode() fs.FileMode  { return i.mode }
func (i info) ModTime() time.Time { return i.time }
func (i info) IsDir() bool        { return i.mode.IsDir() }
func (i info) Sys() any           { return nil }

func (d *FS) info(dir string, f *fat.FileInfo) info {
	i := info{dir + "/" + f.Name(), f.Name(), f.Size(), f.Mode(), f.ModTime()}
	if n := d.open[i.path]; n != nil {
		i.size = n.Size()
	}
	return i
}

// lookup finds a file by its path, in any case.
func (d *FS) lookup(name string) (info, error) {
	i := info{name: ".", mode: fs.ModeDir | 0o777}
	if !fs.ValidPath(name) || strings.Contains(name, `\`) {
		return i, fs.ErrInvalid
	} else if name == "." {
		return i, nil
	}
	for part := range strings.SplitSeq(name, "/") {
		var f fat.FileInfo
		if err := d.fat.Stat(i.path+"/"+part, &f); err != nil {
			return i, err
		}
		i = d.info(i.path, &f)
	}
	return i, nil
}

func (d *FS) list(i info) ([]fs.DirEntry, error) {
	var dir fat.Dir
	if err := d.fat.OpenDir(&dir, i.path+"/"); err != nil {
		return nil, err
	}
	var list []fs.DirEntry
	for {
		var f fat.FileInfo
		if err := dir.ReadNext(&f); err == io.EOF {
			break
		} else if err != nil {
			return nil, err
		}
		list = append(list, fs.FileInfoToDirEntry(d.info(i.path, &f)))
	}
	slices.SortFunc(list, func(a, b fs.DirEntry) int { return cmp.Compare(a.Name(), b.Name()) })
	return list, nil
}

// Stat implements fs.StatFS.
func (d *FS) Stat(name string) (fs.FileInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	i, err := d.lookup(name)
	if err != nil {
		return nil, d.error("stat", name, err)
	}
	return i, nil
}

// ReadDir implements fs.ReadDirFS.
func (d *FS) ReadDir(name string) ([]fs.DirEntry, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	i, err := d.lookup(name)
	if err == nil && !i.IsDir() {
		err = errNotDir
	}
	if err != nil {
		return nil, d.error("readdir", name, err)
	}
	list, err := d.list(i)
	return list, d.error("readdir", name, err)
}

// Open implements fs.FS. The file is a *File.
func (d *FS) Open(name string) (fs.File, error) {
	f, err := d.OpenFile(name, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// Create is like os.Create.
func (d *FS) Create(name string) (*File, error) {
	return d.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o666)
}

// OpenFile is like os.OpenFile. FAT has no permissions, perm is ignored.
func (d *FS) OpenFile(name string, flag int, perm fs.FileMode) (*File, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	f, err := d.openFile(name, flag)
	if err != nil {
		return nil, d.error("open", name, err)
	}
	return f, nil
}

func (d *FS) openFile(name string, flag int) (*File, error) {
	write := flag&(os.O_WRONLY|os.O_RDWR) != 0
	if d.readOnly && (write || flag&(os.O_CREATE|os.O_TRUNC) != 0) {
		return nil, fs.ErrPermission
	}
	i, err := d.lookup(name)
	switch {
	case flag&os.O_CREATE != 0 && errors.Is(err, fs.ErrNotExist):
		var f fat.File
		if err := d.fat.OpenFile(&f, "/"+name, fat.ModeRW|fat.ModeCreateNew); err != nil {
			return nil, err
		}
		if err := errors.Join(f.Close(), d.cache.flush()); err != nil {
			return nil, err
		}
		if i, err = d.lookup(name); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	case flag&os.O_CREATE != 0 && flag&os.O_EXCL != 0:
		return nil, fs.ErrExist
	}
	f := &File{fs: d, name: name, flag: flag, info: i}
	if i.IsDir() {
		if write {
			return nil, errIsDir
		}
		return f, nil
	}
	writable := !d.readOnly && i.mode&0o200 != 0
	if write && !writable {
		return nil, fs.ErrPermission
	}
	if f.node = d.open[i.path]; f.node == nil {
		f.node = &node{path: i.path}
		mode := fat.ModeRead
		if writable {
			mode = fat.ModeRW
		}
		if err := d.fat.OpenFile(&f.node.File, i.path, mode); err != nil {
			return nil, err
		}
		d.open[i.path] = f.node
	}
	f.node.refs++
	if write && flag&os.O_TRUNC != 0 {
		if err := f.node.Truncate(0); err != nil {
			f.close()
			return nil, err
		}
	}
	return f, nil
}

// WriteFile is like os.WriteFile.
func (d *FS) WriteFile(name string, data []byte, perm fs.FileMode) error {
	f, err := d.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Close())
}

// Mkdir is like os.Mkdir.
func (d *FS) Mkdir(name string, perm fs.FileMode) error {
	return d.change("mkdir", name, func() error {
		if _, err := d.lookup(name); err == nil {
			return fs.ErrExist
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return d.fat.Mkdir("/" + name)
	})
}

// MkdirAll is like os.MkdirAll.
func (d *FS) MkdirAll(name string, perm fs.FileMode) error {
	if i, err := d.Stat(name); err == nil {
		if !i.IsDir() {
			return &fs.PathError{Op: "mkdir", Path: name, Err: errNotDir}
		}
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := d.MkdirAll(path.Dir(name), perm); err != nil {
		return err
	}
	if err := d.Mkdir(name, perm); !errors.Is(err, fs.ErrExist) {
		return err
	}
	return nil
}

// Remove is like os.Remove, but the file must not be open.
func (d *FS) Remove(name string) error {
	return d.change("remove", name, func() error {
		i, err := d.lookup(name)
		if err != nil {
			return err
		} else if d.busy(i) {
			return errOpen
		}
		return d.fat.Remove(i.path)
	})
}

// Rename is like os.Rename and replaces newname if it is a file. Neither must
// be open. A loss of power at the wrong moment can leave only oldname.
func (d *FS) Rename(oldname, newname string) error {
	return d.change("rename", oldname, func() error {
		from, err := d.lookup(oldname)
		if err != nil {
			return err
		}
		dir, err := d.lookup(path.Dir(newname))
		if err != nil {
			return err
		} else if from.path == "" || strings.HasPrefix(dir.path+"/", from.path+"/") {
			return fs.ErrInvalid // a directory cannot move into itself
		}
		to, err := d.lookup(newname)
		switch {
		case err != nil && !errors.Is(err, fs.ErrNotExist):
			return err
		case d.busy(from) || err == nil && d.busy(to):
			return errOpen
		case err == nil && to.path != from.path:
			if to.IsDir() || from.IsDir() {
				return fs.ErrExist
			} else if err := d.fat.Remove(to.path); err != nil {
				return err
			}
		}
		return d.fat.Rename(from.path, dir.path+"/"+path.Base(newname))
	})
}

func (d *FS) change(op, name string, f func() error) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.readOnly {
		return d.error(op, name, fs.ErrPermission)
	}
	return d.done(op, name, f())
}

// busy reports whether a file, or one below a directory, is open.
func (d *FS) busy(i info) bool {
	for p := range d.open {
		if strings.HasPrefix(p+"/", i.path+"/") {
			return true
		}
	}
	return false
}
