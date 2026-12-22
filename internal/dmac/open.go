//go:build tamago

package dmac

import (
	"sync"

	"github.com/jeonghyeon-net/go-raspi5/board"
)

// Open returns RP1's DMA controller.
var Open = sync.OnceValues(func() (*Controller, error) {
	w, err := board.RP1(0x188000)
	if err != nil {
		return nil, err
	}
	c, err := New(w, board.RP1Line(40), board.DMA)
	if err != nil {
		return nil, err
	}
	c.Nap = board.Nap
	return c, nil
})
