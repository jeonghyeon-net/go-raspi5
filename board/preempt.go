//go:build tamago

package board

import (
	"sync/atomic"
	"unsafe"
)

// Preemption. Go stops goroutines that run for long, also in loops without
// function calls, with a Unix signal. Here a timer interrupts each core every
// 250 µs (irq.s), and safePoint decides. If the goroutine should give way and
// is at a point where the runtime allows it, the handler makes it call
// runtime.asyncPreempt, like the runtime's own signal handler does. Elsewhere,
// such as in assembly, it is asked to do so at its next function call.
//
// A goroutine gives way after 10 ms, as everywhere in Go. If an interrupt waits
// to be handled, a timer is due, a goroutine was woken on this core or the
// garbage collector asks for it, it does much sooner, so that drivers keep up
// also when all cores are busy. Those that
// have just started are left alone: they may be the ones that handle it.

const (
	maxRun = 10_000_000 // ns
	minRun = 100_000
)

func startTick()
func getg() uintptr

// Fields of runtime.g, m and p. The handler runs on the stack of gsignal.
const (
	gStackguard0 = 16
	gM           = 48
	gPreempt     = 177
	mGsignal     = 72
	mCurg        = 136
	mP           = 160
	pSchedtick   = 16
	pM           = 48
	pRunqhead    = 400
	pRunqtail    = 404
	pTimers      = 13672

	stackPreempt = ^uintptr(1313) // runtime.stackPreempt
)

func field(p uintptr, off uintptr) *uintptr { return (*uintptr)(unsafe.Pointer(p + off)) }

func init() {
	g := getg()
	m := *field(g, gM)
	gsignal := *field(m, mGsignal)
	if *field(m, mCurg) != g || gsignal == 0 || *field(gsignal, gM) != m || *field(*field(m, mP), pM) != m {
		panic("board: unknown version of the Go runtime")
	}
	startTick()
}

//go:linkname isAsyncSafePoint runtime.isAsyncSafePoint
func isAsyncSafePoint(gp, pc, sp, lr uintptr) (bool, uintptr)

//go:linkname wakeTime runtime.(*timers).wakeTime
func wakeTime(timers uintptr) int64

// running is what a core has been doing since when: the scheduler counts up
// schedtick with each time slice it gives.
var running [Cores]struct {
	p, schedtick uintptr
	since        int64
	_            [5]uint64 // a cache line each
}

// safePoint returns where goroutine gp, interrupted at pc, can resume after a
// preemption, or 0 if it goes on.
func safePoint(gp, pc, sp, lr uintptr) uintptr {
	m := *field(gp, gM)
	curg, p := *field(m, mCurg), *field(m, mP)
	if curg == 0 || p == 0 {
		return 0 // the scheduler
	}
	now, tick, r := nanotime(), uintptr(*(*uint32)(unsafe.Pointer(p + pSchedtick))), &running[procID()]
	if r.p != p || r.schedtick != tick {
		r.p, r.schedtick, r.since = p, tick, now
	}
	preempt := (*bool)(unsafe.Pointer(curg + gPreempt))
	if ran := now - r.since; !*preempt && ran < maxRun && (ran < minRun || !queued(p) && !irqWaiting() && !timerDue(p, now)) {
		return 0
	}
	r.p = 0 // what runs next may inherit the time slice, but has just started
	if ok, resume := isAsyncSafePoint(gp, pc, sp, lr); ok {
		return resume
	}
	*preempt = true // like runtime.preemptone
	*field(curg, gStackguard0) = stackPreempt
	return 0
}

// queued tells whether goroutines wait for this core. Those that gave way wait
// in a queue of all cores instead.
func queued(p uintptr) bool {
	return *(*uint32)(unsafe.Pointer(p + pRunqhead)) != *(*uint32)(unsafe.Pointer(p + pRunqtail))
}

// irqWaiting tells whether the dispatcher has interrupts to handle.
func irqWaiting() bool {
	for i := range irqPending {
		if atomic.LoadUint64(&irqPending[i]) != 0 {
			return true
		}
	}
	return false
}

func timerDue(p uintptr, now int64) bool {
	when := wakeTime(p + pTimers)
	return when != 0 && when <= now
}
