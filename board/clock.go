//go:build tamago

package board

import (
	"sync/atomic"
	"time"
	"unsafe"
)

// wall is what the time of day is ahead of nanotime.
var wall atomic.Int64

// SetTime sets the clock that time.Now reads. It starts at 1970. Timers and
// the differences between times do not notice the change.
func SetTime(t time.Time) { wall.Store(t.UnixNano() - nanotime()) }

//go:linkname runtimeNow time.now
func runtimeNow() (sec int64, nsec int32, mono int64)

func now() (sec int64, nsec int32, mono int64) {
	mono = nanotime()
	t := mono + wall.Load()
	return t / 1e9, int32(t % 1e9), mono
}

// initClock puts now in the place of the runtime's function, for which the
// time of day and the time that runs the timers are one: setting it would
// fire every timer. The first instruction becomes a branch to now.
func initClock() {
	from, to := runtimeNow, now
	pc := **(**uintptr)(unsafe.Pointer(&from))
	offset := **(**uintptr)(unsafe.Pointer(&to)) - pc
	*(*uint32)(unsafe.Pointer(pc)) = 0x14000000 | uint32(offset>>2)&0x3ffffff
	CPU.CleanDataCache(uint(pc), 4)
	flushInstructions()
}

func flushInstructions()
