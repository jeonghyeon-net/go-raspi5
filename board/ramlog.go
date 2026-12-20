//go:build tamago && ramlog

package board

import (
	"sync/atomic"
	"time"
	"unsafe"
)

// With the build tag ramlog the console is also kept in memory, for boards
// without a serial cable: the program restarts the board when it ends, or
// after three minutes, and `raspi5 try` then reads the text from Linux. Three
// copies lie where Linux keeps its contiguous memory, which a boot rarely
// touches.
const (
	ramEnd  = 0x3a000000
	logSize = 1 << 20
)

var (
	logs   = [...]uintptr{0x3b000000, 0x3c000000, 0x3d000000}
	logPos atomic.Uint32
)

func initLog() {
	Watchdog(15 * time.Second) // a hang from here on resets the board
	for _, a := range logs {
		uncached(uint64(a), uint64(a)+2<<20)
		clear(unsafe.Slice((*byte)(unsafe.Pointer(a)), logSize))
	}
	for _, c := range []byte("RASPI5-LOG\n") {
		logByte(c)
	}
}

//go:nosplit
func logByte(c byte) {
	if n := logPos.Add(1) - 1; n < logSize {
		for _, a := range logs {
			*(*byte)(unsafe.Pointer(a + uintptr(n))) = c
		}
	}
}

func exit() {
	for _, c := range []byte("\nRASPI5-END\n") {
		logByte(c)
	}
	Reboot()
}

func init() {
	go func() {
		for range 36 {
			time.Sleep(5 * time.Second)
			Watchdog(15 * time.Second)
		}
	}()
}
