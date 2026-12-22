//go:build tamago

// This file becomes a part of package runtime in every program that raspi5
// builds (go build -overlay), where it can use the fields of g, m and p by name.
// If a new version of Go no longer has one of them, the build stops here.

package runtime

import "unsafe"

// Where irq.s of package board finds the stack for raspi5Preempt.
var (
	raspi5GM       = unsafe.Offsetof(g{}.m)
	raspi5MGsignal = unsafe.Offsetof(m{}.gsignal)
	raspi5StackHi  = unsafe.Offsetof(g{}.stack) + unsafe.Offsetof(stack{}.hi)
)

const (
	raspi5MaxRun = 10_000_000 // ns
	raspi5MinRun = 100_000
)

// raspi5Running is what a core has been doing since when: the scheduler counts
// up schedtick with each time slice it gives.
var raspi5Running [4]struct {
	p         uintptr
	schedtick uint32
	since     int64
	_         [5]uint64 // a cache line each
}

// raspi5Preempt returns where goroutine gp, interrupted at pc, can resume after
// a preemption, or 0 if it goes on. It runs on the stack of gsignal. urgent
// tells that an interrupt waits to be handled. The goroutine of a reserved core
// only gives way if the runtime asks for it, any other one there does at once.
//
//go:linkname raspi5Preempt
//go:nowritebarrierrec
func raspi5Preempt(gp *g, pc, sp, lr uintptr, core uint64, urgent bool) uintptr {
	defer gp.m.preemptGen.Add(1)
	curg, pp := gp.m.curg, gp.m.p.ptr()
	if curg == nil || pp == nil {
		return 0 // the scheduler
	}
	now, r := nanotime(), &raspi5Running[core]
	if id := uintptr(unsafe.Pointer(pp)); r.p != id || r.schedtick != pp.schedtick {
		r.p, r.schedtick, r.since = id, pp.schedtick, now
	}
	if home := raspi5Home(curg); home == int(core) && !curg.preempt {
		return 0
	} else if ran := now - r.since; !curg.preempt && ran < raspi5MaxRun && home < 0 && raspi5Reserved[core].g < 2 {
		// Goroutines that gave way wait in a queue of all cores, those that
		// were woken on this core in its own.
		when := pp.timers.wakeTime()
		if ran < raspi5MinRun || !urgent && runqempty(pp) && (when == 0 || when > now) {
			return 0
		}
	}
	r.p = 0 // what runs next may inherit the time slice, but has just started
	if ok, resume := isAsyncSafePoint(gp, pc, sp, lr); ok {
		return resume
	}
	curg.preempt = true // like preemptone
	curg.stackguard0 = stackPreempt
	return 0
}
