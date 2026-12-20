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
	reserved = 0x3a000000 // from here on
	logSize  = 1 << 20
)

var (
	logs    = [...]uint64{0x3b000000, 0x3c000000, 0x3d000000}
	logPos  atomic.Uint32
	logging bool
)

func initLog() {
	Watchdog(15 * time.Second) // a hang from here on resets the board
	if logging = dmaStart >= logs[len(logs)-1]+block; !logging {
		return // no board is that small, but config.txt can make it so
	}
	for _, a := range logs {
		uncached(a, block)
		clear(unsafe.Slice((*byte)(unsafe.Pointer(uintptr(window+a))), logSize))
	}
	for _, c := range []byte("RASPI5-LOG\n") {
		logByte(c)
	}
}

//go:nosplit
func logByte(c byte) {
	if !logging {
		return
	}
	if n := logPos.Add(1) - 1; n < logSize {
		for _, a := range logs {
			*(*byte)(unsafe.Pointer(uintptr(window+a) + uintptr(n))) = c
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
