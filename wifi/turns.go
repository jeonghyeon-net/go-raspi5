package wifi

import (
	"context"
	"errors"
	"slices"
	"sync"
)

// The operations of a device, which take turns. One that is above another ends
// it, whether that has begun or still waits.
const (
	rejoin = iota // after a lost link
	scan
	change // Join and Leave: each is above those before it
)

var errInterrupted = errors.New("interrupted by another Join or Leave")

type turns struct {
	busy chan struct{} // holds one value during an operation

	mu      sync.Mutex
	changes int
	waiting []int
	level   int // of the operation
	cancel  context.CancelCauseFunc
}

// begin waits for the turn of an operation. The context that it returns ends
// when another one takes over; the operation must then call end soon.
func (t *turns) begin(ctx context.Context, level int) (_ context.Context, end func(), err error) {
	ctx, cancel := context.WithCancelCause(ctx)
	t.mu.Lock()
	if level == change {
		t.changes++
		level += t.changes
	}
	if t.cancel != nil && t.level < level {
		t.cancel(errInterrupted)
	}
	t.waiting = append(t.waiting, level)
	t.mu.Unlock()

	select {
	case t.busy <- struct{}{}:
	case <-ctx.Done():
		err = context.Cause(ctx)
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	i := slices.Index(t.waiting, level)
	t.waiting = slices.Delete(t.waiting, i, i+1)
	if err == nil && slices.ContainsFunc(t.waiting, func(l int) bool { return l > level }) {
		<-t.busy
		err = errInterrupted
	}
	if err != nil {
		cancel(nil)
		return nil, nil, err
	}
	t.level, t.cancel = level, cancel
	return ctx, func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.cancel = nil
		cancel(nil)
		<-t.busy
	}, nil
}
