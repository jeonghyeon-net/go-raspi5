//go:build tamago

package runtime

import (
	"internal/runtime/atomic"
	goos_overlay "runtime/goos"
	"unsafe"
)

// Reserved cores. Each runs one goroutine and nothing else: while it waits, the
// core does too, and what it makes runnable goes to the queue of all cores.
// overlay.go has the calls to these functions from the scheduler.
//
// A core that is not reserved takes the goroutine over if its own cannot run
// it. After the world was stopped each core gets its goroutine back: on another one
// all that it works with would be far away.

// raspi5Reserved is indexed by m.procid, the number of the core.
var raspi5Reserved [4]struct {
	g     guintptr
	goid  uint64
	ready atomic.Uint32 // g can run
	runs  atomic.Uint64 // how often it began to run
	_     [4]uint64     // a cache line each
}

// raspi5Home returns the core reserved for gp, or -1.
//
//go:nosplit
func raspi5Home(gp *g) int {
	for i := range raspi5Reserved {
		if r := &raspi5Reserved[i]; r.g.ptr() == gp && r.goid == gp.goid {
			return i
		}
	}
	return -1
}

// raspi5Reserve reserves a core for the calling goroutine and moves it there.
// It returns 0 if only core 0 is left for everything else, which takes the
// interrupts of devices.
//
//go:linkname raspi5Reserve
func raspi5Reserve() int {
	gp := getg()
	if i := raspi5Home(gp); i >= 0 {
		return i
	}
	for i := len(raspi5Reserved) - 1; i > 0; i-- {
		r := &raspi5Reserved[i]
		if r.g.cas(0, 1) {
			r.goid = gp.goid
			r.runs.Store(0)
			r.g.cas(1, guintptr(unsafe.Pointer(gp)))
			raspi5Interrupt(uint64(i))
			Gosched()
			return i
		}
	}
	return 0
}

// raspi5Release gives the core of the calling goroutine back.
//
//go:linkname raspi5Release
func raspi5Release() {
	if i := raspi5Home(getg()); i >= 0 {
		raspi5Reserved[i].g.set(nil)
	}
}

// raspi5Runs returns how often the goroutine of a reserved core began to run
// there.
//
//go:linkname raspi5Runs
func raspi5Runs(core int) uint64 { return raspi5Reserved[core].runs.Load() }

// raspi5AtHome reports whether the calling goroutine runs on its own core.
//
//go:linkname raspi5AtHome
//go:nosplit
func raspi5AtHome() bool {
	gp := getg()
	return raspi5Home(gp) == int(gp.m.procid)
}

// raspi5Next is what a core does when it looks for a goroutine to run. again
// tells the scheduler to start over.
func raspi5Next() (gp *g, again bool) {
	mp := getg().m
	own := &raspi5Reserved[mp.procid]
	if own.g < 2 {
		// A reserved core whose goroutine naps does not look at its timers, and the others
		// would do so only once they have nothing else to do.
		for _, pp := range allp {
			if mp := pp.m.ptr(); mp != nil && raspi5Reserved[mp.procid].g > 1 {
				pp.timers.check(0, nil)
			}
		}
		for i := range raspi5Reserved {
			r := &raspi5Reserved[i]
			if r.ready.Load() != 0 && !raspi5Awake(uint64(i)) && r.ready.CompareAndSwap(1, 0) {
				r.runs.Add(1)
				return r.g.ptr(), false
			}
		}
		return nil, false
	}
	if mp.spinning { // it does not look for work any more
		mp.spinning = false
		sched.nmspinning.Add(-1)
	}
	pp := mp.p.ptr()
	for {
		gp := own.g.ptr()
		if gp == nil || gp.goid != own.goid || readgstatus(gp)&^_Gscan == _Gdead {
			own.g.set(nil)
			return nil, true
		}
		if own.ready.CompareAndSwap(1, 0) {
			own.runs.Add(1)
			return gp, false
		}
		if sched.gcwaiting.Load() || pp.runSafePointFn != 0 {
			return nil, true
		}
		for !runqempty(pp) {
			if gp, _ := runqget(pp); gp != nil {
				lock(&sched.lock)
				globrunqput(gp)
				unlock(&sched.lock)
			}
		}
		pp.timers.check(0, nil)
		if !sched.runq.empty() && sched.npidle.Load() != 0 {
			wakep() // the scheduler took this core for one that would do it
		}
		goos_overlay.Idle(-1)
	}
}

// raspi5Awake reports whether a core has a P, without which it cannot run Go, or
// has been given one and is about to wake up.
func raspi5Awake(core uint64) bool {
	for _, pp := range allp {
		if mp := pp.m.ptr(); mp != nil && mp.procid == core {
			return true
		}
	}
	for mp := allm; mp != nil; mp = mp.alllink {
		if mp.procid == core && atomic.Loaduintptr((*uintptr)(&mp.nextp)) != 0 {
			return true
		}
	}
	return false
}

// raspi5Give gives pp to mp, which is about to wake up. At no time does it look
// as if it had none.
//
//go:nowritebarrierrec
func raspi5Give(mp *m, pp *p) {
	atomic.Storeuintptr((*uintptr)(&mp.nextp), uintptr(unsafe.Pointer(pp)))
	atomic.Storeuintptr((*uintptr)(&pp.m), 0)
}

// raspi5Put makes gp runnable if a reserved core is involved, or returns false.
func raspi5Put(pp *p, gp *g) bool {
	if i := raspi5Home(gp); i >= 0 {
		raspi5Reserved[i].ready.Store(1)
		goos_overlay.Wake(uint64(i))
		return true
	}
	if mp := pp.m.ptr(); mp == nil || raspi5Reserved[mp.procid].g < 2 {
		return false
	}
	lock(&sched.lock)
	globrunqput(gp)
	unlock(&sched.lock)
	return true
}

// raspi5Keep reports whether pp, which has nothing to run, was on a reserved
// core when the world stopped: it goes back there when the world starts.
func raspi5Keep(pp *p) bool {
	mp := pp.oldm.get()
	return mp != nil && raspi5Reserved[mp.procid].g > 1
}

// raspi5Busy reports whether pp runs the goroutine of its reserved core.
func raspi5Busy(pp *p) bool {
	mp := pp.m.ptr()
	return mp != nil && pp.status == _Prunning && mp.curg != nil && raspi5Reserved[mp.procid].g.ptr() == mp.curg
}

// raspi5Later reports whether pp need not stop yet: when the world stops, the
// goroutines of reserved cores run on until all others have stopped, which can
// take milliseconds if one of them clears or copies much memory.
func raspi5Later(pp *p) bool {
	return sched.gcwaiting.Load() && !freezing.Load() && raspi5Busy(pp) && !raspi5Last()
}

// raspi5Last reports whether all that have to stop still are on reserved cores.
func raspi5Last() bool {
	n := int32(0)
	for _, pp := range allp {
		if raspi5Busy(pp) {
			n++
		}
	}
	return sched.stopwait <= n
}

// raspi5Stopped is called with sched.lock held when a P has stopped.
func raspi5Stopped() {
	if sched.stopwait > 0 && raspi5Last() {
		for _, pp := range allp {
			if raspi5Busy(pp) {
				preemptone(pp)
			}
		}
	}
}

// raspi5Shared returns how many cores are not reserved. The garbage collector
// takes a quarter of their time, and at most half when memory is short: counted
// with all four, that would be the whole of the last one. It is called when a
// collection begins, with the world stopped.
func raspi5Shared(now int64) int {
	n := gomaxprocs
	for i := range raspi5Reserved {
		if raspi5Reserved[i].g > 1 {
			n--
		}
	}
	if n = max(n, 1); n != gcCPULimiter.nprocs {
		gcCPULimiter.resetCapacity(now, n)
	}
	return int(n)
}

// preemptM has a core call raspi5Preempt now, instead of at its next tick.
func preemptM(mp *m) { raspi5Interrupt(mp.procid) }

// raspi5Interrupt sends software interrupt 15 to a core. The store makes what
// was written before visible first.
func raspi5Interrupt(core uint64) {
	const sgir = 0x10_7fff_9f00
	atomic.StoreRel((*uint32)(unsafe.Pointer(uintptr(sgir))), 1<<(16+core)|15)
}

// raspi5Sbrk is sbrk for the arenas of the heap. It does not clear them, up to
// all of a large allocation at once: the heap clears what it takes from an
// arena whose zeroedBase says that it was used.
func raspi5Sbrk(n uintptr) unsafe.Pointer {
	p := bloc
	if n = memRound(n); p+n > g0.stack.lo {
		return nil
	}
	bloc += n
	blocMax = max(blocMax, bloc)
	return unsafe.Pointer(p)
}
