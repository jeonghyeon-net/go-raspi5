//go:build tamago

package gpio

import (
	"sync"

	"github.com/jeonghyeon-net/go-raspi5/board"
)

var open = sync.OnceValues(func() (*chip, error) {
	w, err := board.RP1(0)
	if err != nil {
		return nil, err
	}
	c := &chip{w: w}
	for b := range c.lines {
		c.lines[b] = board.RP1Line(b)
	}
	return c, nil
})

// Open returns GPIO n: 0-27 are on the header, 28-53 on the board itself.
func Open(n int) (*Pin, error) {
	c, err := open()
	if err != nil {
		return nil, err
	}
	return c.pin(n)
}
