package leader

import (
	"context"
	"sync"
)

// termPhase is where one campaign of an elector is.
type termPhase int

const (
	// campaigning: trying to acquire the Lease.
	campaigning termPhase = iota
	// leading: acquired; the guarded work runs.
	leading
	// over: the work returned, or the campaign ended before it started.
	over
)

// leaderTerm coordinates one campaign: the guarded work starts at most once,
// never after the campaign ended, and the Lease is released only after the
// work returned. Without it, a ctx that ends just as the Lease is acquired
// could release the Lease while the work starts with an open fence.
type leaderTerm struct {
	ctx          context.Context // the elector's caller's
	stopElecting context.CancelFunc
	fence        *fence

	mu    sync.Mutex
	phase termPhase
	work  sync.WaitGroup
	lost  bool
}

// watch ends a campaign that has not acquired the Lease when ctx ends; a term
// that leads is ended by lead's return instead. It returns when ctx ends or
// done is closed.
func (t *leaderTerm) watch(done <-chan struct{}) {
	select {
	case <-t.ctx.Done():
	case <-done:
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.phase == campaigning {
		t.phase = over
		t.stopElecting()
	}
}

// lead runs the guarded work for a term whose Lease was just acquired, with
// a context that ends when leadCtx (the Lease is lost) or the caller's ctx
// ends.
func (t *leaderTerm) lead(leadCtx context.Context, work func(context.Context), acquired func()) {
	t.mu.Lock()
	if t.phase != campaigning {
		t.mu.Unlock()
		return
	}
	t.phase = leading
	t.fence.setLeading(true)
	t.work.Add(1)
	t.mu.Unlock()
	defer t.work.Done()
	acquired()

	workCtx, stop := context.WithCancel(leadCtx)
	defer stop()
	go func() {
		select {
		case <-t.ctx.Done():
			stop()
		case <-workCtx.Done():
		}
	}()
	work(workCtx)

	t.mu.Lock()
	// client-go cancels leadCtx before calling OnStoppedLeading. The work
	// can return first. Record the cause before we cancel the election
	// ourselves on a voluntary return or caller shutdown.
	if leadCtx.Err() != nil && t.ctx.Err() == nil {
		t.lost = true
	}
	t.phase = over
	t.fence.setLeading(false)
	t.mu.Unlock()
	// The work stopped, because the Lease was lost, ctx ended or it returned
	// on its own: release the Lease rather than hold it with nothing done
	// under it. The elector campaigns again unless ctx ended.
	t.stopElecting()
}

// stopped closes the fence immediately and records a loss if the guarded
// work has not yet observed the cancelled leadership context.
func (t *leaderTerm) stopped() {
	t.fence.setLeading(false)
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.phase == leading && t.ctx.Err() == nil {
		t.lost = true
	}
}

// end waits for the work to return once the elector's Run returned, and
// reports whether the Lease was lost.
func (t *leaderTerm) end() (lost bool) {
	t.mu.Lock()
	if t.phase == campaigning {
		t.phase = over
	}
	t.mu.Unlock()
	t.work.Wait()
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.lost
}
