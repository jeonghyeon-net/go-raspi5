package disk

import "io"

const (
	lineSize = 64 << 10
	lines    = 16
	runSize  = 512 << 10
)

// cache is between the file system, which reads and writes single clusters
// and sectors, and the device, which is fast only with long transfers. It
// reads ahead, and joins writes to consecutive sectors. Writes reach the
// device in the order they were made, the last ones with flush.
type cache struct {
	dev  *Partition
	line [lines]struct {
		at   int64 // -1: empty
		used int
		data []byte
	}
	clock int
	run   []byte // written, but not yet on the device
	runAt int64
	err   error // the device's last error, which the file system does not pass on
}

func newCache(dev *Partition) *cache {
	c := &cache{dev: dev, run: make([]byte, 0, runSize)}
	for i := range c.line {
		c.line[i].at = -1
		c.line[i].data = make([]byte, lineSize)
	}
	return c
}

func (c *cache) ReadBlocks(p []byte, block int64) (int, error) {
	off := block * sector
	if len(p) >= lineSize {
		return c.read(p, off)
	}
	for n := 0; n < len(p); {
		data, err := c.fetch((off + int64(n)) / lineSize * lineSize)
		if err != nil {
			return n, err
		}
		n += copy(p[n:], data[(off+int64(n))%lineSize:])
	}
	return len(p), nil
}

// fetch returns the line at offset at.
func (c *cache) fetch(at int64) ([]byte, error) {
	c.clock++
	old := &c.line[0]
	for i := range c.line {
		l := &c.line[i]
		if l.at == at {
			l.used = c.clock
			return l.data, nil
		} else if l.used < old.used {
			old = l
		}
	}
	old.at = -1
	if n, err := c.read(old.data, at); err != nil && (err != io.EOF || n == 0) {
		return nil, err
	}
	old.at, old.used = at, c.clock
	return old.data, nil
}

func (c *cache) read(p []byte, off int64) (int, error) {
	if err := c.flush(); err != nil {
		return 0, err
	}
	return c.check(c.dev.ReadAt(p, off))
}

func (c *cache) WriteBlocks(p []byte, block int64) (int, error) {
	off := block * sector
	for i := range c.line {
		l := &c.line[i]
		if d := off - l.at; l.at < 0 || d >= lineSize || d <= -int64(len(p)) {
			continue
		} else if d >= 0 {
			copy(l.data[d:], p)
		} else {
			copy(l.data, p[-d:])
		}
	}
	if off != c.runAt+int64(len(c.run)) || len(c.run)+len(p) > runSize {
		if err := c.flush(); err != nil {
			return 0, err
		}
		c.runAt = off
	}
	if len(p) > runSize {
		return c.check(c.dev.WriteAt(p, off))
	}
	c.run = append(c.run, p...)
	return len(p), nil
}

// EraseBlocks writes zeros, which the file system relies on.
func (c *cache) EraseBlocks(block, n int64) error {
	_, err := c.WriteBlocks(make([]byte, n*sector), block)
	return err
}

func (c *cache) flush() error {
	if len(c.run) == 0 {
		return nil
	}
	_, err := c.check(c.dev.WriteAt(c.run, c.runAt))
	c.run = c.run[:0]
	return err
}

// sync flushes, and waits until the device has stored everything.
func (c *cache) sync() error {
	if err := c.flush(); err != nil {
		return err
	}
	return c.dev.Sync()
}

func (c *cache) check(n int, err error) (int, error) {
	if err != nil && err != io.EOF {
		c.err = err
	}
	return n, err
}
