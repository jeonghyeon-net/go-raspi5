//go:build tamago

package board

import _ "unsafe" // linkname

// Reserve gives the calling goroutine a core of its own, for work with
// deadlines such as audio: no other goroutine, no part of the garbage collector
// and no device's interrupt runs there, and it does not have to give way. When
// it waits, for a channel for example, its core waits too, and it goes on within
// microseconds. The core is free again after Release or when the goroutine ends.
//
// The garbage collector still stops all goroutines twice in each of its cycles,
// usually for less than 0.1 ms. Those with a core of their own are stopped last,
// when all others have stopped already.
//
// Reserve returns the number of the core: 1, 2 or 3, or 0 if all three are
// taken. The rest of the program, with the drivers, shares those that are left.
func Reserve() (core int) { return reserve() }

// Release ends what Reserve began, for the calling goroutine.
func Release() { release() }

// Stops returns how often the goroutine of a reserved core was stopped since
// Reserve, by the garbage collector or because it waited. Nap does not count.
func Stops(core int) uint64 { return max(runs(core), 1) - 1 }

// Nap is the fastest way for goroutines with a core of their own to wait for
// each other. It puts the core to sleep until another one calls Wake or takes an
// interrupt, but for 20 µs at most, so call it in a loop:
//
//	for !work.Load() {
//		if !board.Nap() {
//			runtime.Gosched()
//		}
//	}
//
// It returns false, at once, if the calling goroutine has no core of its own.
//
// Its call is where the garbage collector can stop such a loop, as the interrupt
// for that finds the core in wfe, which is assembly.
//
//go:noinline
func Nap() bool {
	if !atHome() {
		return false
	}
	wfe()
	return true
}

// Wake ends every Nap. What was written before it is visible then.
func Wake() { sev() }

//go:linkname reserve runtime.raspi5Reserve
func reserve() int

//go:linkname release runtime.raspi5Release
func release()

//go:linkname runs runtime.raspi5Runs
func runs(core int) uint64

//go:linkname atHome runtime.raspi5AtHome
func atHome() bool
