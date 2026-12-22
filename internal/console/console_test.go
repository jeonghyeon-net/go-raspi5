package console

import (
	"bytes"
	"sync"
	"testing"
)

// port is a UART whose FIFO holds 32 bytes.
type port struct {
	sent []byte
	fifo int
}

func (p *port) put(c byte) bool {
	if p.fifo == 32 {
		return false
	}
	p.fifo++
	p.sent = append(p.sent, c)
	return true
}

func TestSlowPort(t *testing.T) {
	p := &port{}
	c := &Console{Put: p.put}
	text := bytes.Repeat([]byte("0123456789"), 100)
	for _, b := range text {
		c.Write(b) // would never return if it waited for the port
	}
	if len(p.sent) != 32 {
		t.Errorf("%d bytes sent, want what the FIFO holds", len(p.sent))
	}
	for range len(text) / 32 {
		p.fifo = 0
		c.Drain()
	}
	if !bytes.Equal(p.sent, text) {
		t.Errorf("%d bytes sent of %d, or in another order", len(p.sent), len(text))
	}
}

func TestFull(t *testing.T) {
	var sent []byte
	c := &Console{}
	c.Put = func(b byte) bool { // takes a byte only when nothing else has room
		if c.next.Load()-c.first.Load() < uint32(len(c.buf)) {
			return false
		}
		sent = append(sent, b)
		return true
	}
	text := bytes.Repeat([]byte("abcdefg"), len(c.buf)/3)
	for _, b := range text {
		c.Write(b)
	}
	c.Put = func(b byte) bool { sent = append(sent, b); return true }
	c.Flush()
	if !bytes.Equal(sent, text) {
		t.Errorf("%d bytes sent of %d, or in another order", len(sent), len(text))
	}
}

func TestWriters(t *testing.T) {
	n := 0
	c := &Console{Put: func(byte) bool { n++; return n%3 != 0 }}
	var all sync.WaitGroup
	for range 4 {
		all.Go(func() {
			for range 1000 {
				c.Write('x')
				c.Drain()
			}
		})
	}
	all.Wait()
	n = 0
	sent := 0
	c.Put = func(byte) bool { sent++; return true }
	left := int(c.next.Load() - c.first.Load())
	if c.Flush(); sent != left || c.next.Load() != 4000 {
		t.Errorf("%d bytes left of %d, %d flushed", left, c.next.Load(), sent)
	}
}
