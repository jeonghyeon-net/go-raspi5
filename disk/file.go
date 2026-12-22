package disk

import (
	"io"
	"io/fs"
	"os"
)

// File is an open file or directory, like an os.File.
type File struct {
	fs   *FS
	name string
	flag int
	info info
	node *node // nil: a directory
	off  int64
	list []fs.DirEntry // what ReadDir still has to return
	read bool          // list is set
	gone bool          // closed
}

var (
	_ fs.ReadDirFile = (*File)(nil)
	_ io.ReaderAt    = (*File)(nil)
	_ io.WriterAt    = (*File)(nil)
	_ io.Seeker      = (*File)(nil)
)

// use locks the file system and checks that the file can do op.
func (f *File) use(op string, write bool) (unlock func(), err error) {
	f.fs.mu.Lock()
	switch {
	case f.gone:
		err = fs.ErrClosed
	case f.node == nil:
		err = errIsDir
	case write && f.flag&(os.O_WRONLY|os.O_RDWR) == 0, !write && f.flag&os.O_WRONLY != 0:
		err = fs.ErrPermission
	}
	if err != nil {
		f.fs.mu.Unlock()
		return nil, f.fs.error(op, f.name, err)
	}
	return f.fs.mu.Unlock, nil
}

// Name returns the name the file was opened with.
func (f *File) Name() string { return f.name }

// Stat implements fs.File.
func (f *File) Stat() (fs.FileInfo, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if f.gone {
		return nil, f.fs.error("stat", f.name, fs.ErrClosed)
	}
	i := f.info
	if f.node != nil {
		i.size = f.node.Size()
	}
	return i, nil
}

// Read implements io.Reader.
func (f *File) Read(p []byte) (int, error) {
	unlock, err := f.use("read", false)
	if err != nil {
		return 0, err
	}
	defer unlock()
	n, err := f.readAt(p, f.off)
	f.off += int64(n)
	if n > 0 && err == io.EOF {
		err = nil
	}
	return n, err
}

// ReadAt implements io.ReaderAt.
func (f *File) ReadAt(p []byte, off int64) (int, error) {
	unlock, err := f.use("read", false)
	if err != nil {
		return 0, err
	}
	defer unlock()
	return f.readAt(p, off)
}

func (f *File) readAt(p []byte, off int64) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	f.fs.cache.lend(p)
	n, err := f.node.ReadAt(p, off)
	f.fs.cache.settle()
	return n, f.fs.error("read", f.name, err)
}

// Write implements io.Writer. Data is safe on the device after Sync or Close.
func (f *File) Write(p []byte) (int, error) {
	unlock, err := f.use("write", true)
	if err != nil {
		return 0, err
	}
	defer unlock()
	if f.flag&os.O_APPEND != 0 {
		f.off = f.node.Size()
	}
	n, err := f.writeAt(p, f.off)
	f.off += int64(n)
	return n, err
}

// WriteAt implements io.WriterAt. A gap after the old end is filled with zeros.
func (f *File) WriteAt(p []byte, off int64) (int, error) {
	unlock, err := f.use("write", true)
	if err != nil {
		return 0, err
	}
	defer unlock()
	return f.writeAt(p, off)
}

func (f *File) writeAt(p []byte, off int64) (n int, err error) {
	if off > f.fs.maxSize-int64(len(p)) {
		err = errTooLong
	} else if len(p) > 0 {
		f.fs.cache.lend(p)
		n, err = f.node.WriteAt(p, off)
		if err == io.ErrShortWrite {
			err = errFull
		}
		f.fs.cache.settle()
	}
	return n, f.fs.error("write", f.name, err)
}

// Seek implements io.Seeker.
func (f *File) Seek(offset int64, whence int) (int64, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if f.gone {
		return 0, f.fs.error("seek", f.name, fs.ErrClosed)
	}
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += f.off
	case io.SeekEnd:
		if f.node != nil {
			offset += f.node.Size()
		}
	default:
		offset = -1
	}
	if offset < 0 {
		return 0, f.fs.error("seek", f.name, fs.ErrInvalid)
	}
	f.off = offset
	if f.node == nil {
		f.list, f.read = nil, false // a directory starts again
	}
	return offset, nil
}

// Truncate is like os.File's.
func (f *File) Truncate(size int64) error {
	unlock, err := f.use("truncate", true)
	if err != nil {
		return err
	}
	defer unlock()
	if size > f.fs.maxSize {
		err = errTooLong
	} else {
		err = f.node.Truncate(size)
	}
	return f.fs.error("truncate", f.name, err)
}

// Sync brings the file's data and size to the device.
func (f *File) Sync() error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if f.gone {
		return f.fs.error("sync", f.name, fs.ErrClosed)
	} else if f.node == nil {
		return nil
	}
	return f.fs.done("sync", f.name, f.node.Sync())
}

// Close implements io.Closer, after a Sync.
func (f *File) Close() error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if f.gone {
		return f.fs.error("close", f.name, fs.ErrClosed)
	}
	return f.close()
}

func (f *File) close() (err error) {
	f.gone = true
	if f.node == nil {
		return nil
	}
	if f.node.refs--; f.node.refs == 0 {
		delete(f.fs.open, f.node.path)
		err = f.node.Close()
	} else {
		err = f.node.Sync()
	}
	if f.flag&(os.O_WRONLY|os.O_RDWR) == 0 {
		return f.fs.error("close", f.name, err)
	}
	return f.fs.done("close", f.name, err)
}

// ReadDir implements fs.ReadDirFile.
func (f *File) ReadDir(n int) ([]fs.DirEntry, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if f.gone {
		return nil, f.fs.error("readdir", f.name, fs.ErrClosed)
	} else if f.node != nil {
		return nil, f.fs.error("readdir", f.name, errNotDir)
	}
	if !f.read {
		list, err := f.fs.list(f.info)
		if err != nil {
			return nil, f.fs.error("readdir", f.name, err)
		}
		f.list, f.read = list, true
	}
	if n <= 0 || n > len(f.list) {
		if n > 0 && len(f.list) == 0 {
			return nil, io.EOF
		}
		n = len(f.list)
	}
	list := f.list[:n:n]
	f.list = f.list[n:]
	return list, nil
}
