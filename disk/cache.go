package disk

import "io"

const (
	lineSize = 64 << 10
	lines    = 16
	runSize  = 128 << 10
	longest  = 512 << 10 // at a time from the device
)

// cache is between the file system, which reads and writes single clusters
// and sectors, and the device, which is fast only with long transfers. It
// reads ahead, and joins writes to consecutive sectors. Writes reach the
// device in the order they were made, the last ones with flush.
//
// Long reads and writes of a file pass it by: the file system asks for one
// cluster after the other, but they are neighbours in the memory of the caller,
// which goes to the device in one piece if they are neighbours there too.
type cache struct {
	dev  *Partition
	line [lines]struct {
		at   int64 // -1: empty
		used int
		data []byte
	}
	clock int
	buf   []byte
	run   []byte // written, but not yet on the device: in buf or lent
	runAt int64

	lent  []byte // of the caller, between lend and settle
	ahead struct {
		i, n int   // these bytes of lent were read already,
		at   int64 // from here on the device
		step int   // how much to read next
	}

	err error // the device's last error, which the file system does not pass on
}

func newCache(dev *Partition) *cache {
	c := &cache{dev: dev, buf: make([]byte, 0, runSize)}
	for i := range c.line {
		c.line[i].at = -1
		c.line[i].data = make([]byte, lineSize)
	}
	return c
}

// lend lets the cache use p, for what a file reads or writes, until settle.
func (c *cache) lend(p []byte) {
	c.lent = p[:len(p):len(p)]
	c.ahead.i = -1
}

// settle is called when the file is done with the memory that was lent.
func (c *cache) settle() {
	if c.index(c.run) >= 0 {
		if len(c.run) > runSize/2 {
			c.flush() // error has what went wrong
		} else {
			c.run = append(c.buf, c.run...) // more may follow
		}
	}
	c.lent = nil
}

// index returns where in lent p begins, or -1.
func (c *cache) index(p []byte) int {
	i := cap(c.lent) - cap(p)
	if len(p) == 0 || i < 0 || i >= len(c.lent) || &c.lent[i] != &p[0] {
		return -1
	}
	return i
}

func (c *cache) ReadBlocks(p []byte, block int64) (int, error) {
	off := block * sector
	if i := c.index(p); i >= 0 && (len(c.lent)-i >= lineSize || i == c.ahead.i) {
		return c.readLent(p, i, off)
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

// readLent reads p, which is lent[i:], and what follows it on the device: more
// each time that this was right.
func (c *cache) readLent(p []byte, i int, off int64) (int, error) {
	a := &c.ahead
	if i != a.i || off != a.at {
		a.n, a.step = 0, lineSize
	}
	if a.n < len(p) {
		if err := c.flush(); err != nil {
			return 0, err
		}
		missing := len(p) - a.n
		rest := c.lent[i+a.n:]
		n, _ := c.dev.ReadAt(rest[:max(missing, min(a.step, len(rest)/sector*sector))], off+int64(a.n))
		if n < missing {
			a.i = -1
			return c.read(p, off) // maybe the error was behind p
		}
		a.n += n
		a.step = min(2*a.step, longest)
	}
	a.i, a.n, a.at = i+len(p), a.n-len(p), off+int64(len(p))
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
	c.ahead.i = -1
	lent, n := c.index(p), len(c.run)
	if n > 0 && off == c.runAt+int64(n) {
		if i := c.index(c.run); i >= 0 && lent == i+n {
			c.run = c.lent[i:][:n+len(p)]
			return len(p), nil
		} else if i < 0 && n+len(p) <= runSize {
			c.run = append(c.run, p...)
			return len(p), nil
		}
	}
	if err := c.flush(); err != nil {
		return 0, err
	}
	c.runAt = off
	if lent >= 0 {
		c.run = p
	} else if len(p) > runSize {
		return c.check(c.dev.WriteAt(p, off))
	} else {
		c.run = append(c.buf, p...)
	}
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
	c.run = nil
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
