package leader

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"k8s.io/utils/clock"
)

// ErrNotLeader is returned by Check on a replica that does not lead.
var ErrNotLeader = errors.New("this replica does not lead")

// ErrFenced is wrapped by the error Check returns on a leader whose last
// accepted renewal is too old for it to be sure no follower took over.
var ErrFenced = errors.New("leadership can no longer be proven")

// Fence tells a caller, just before an effectful call, whether it may still
// make it.
type Fence interface {
	// Check returns nil when the caller may act as leader, else why not.
	Check() error
}

// fence tracks what this replica can prove about its leadership: whether it
// leads, and when it sent the last renewal the API server accepted.
type fence struct {
	clock  clock.PassiveClock
	window time.Duration

	mu        sync.Mutex
	leading   bool
	renewedAt time.Time
	term      int
	refused   func(error)
}

func newFence(c clock.PassiveClock, window time.Duration, refused func(error)) *fence {
	return &fence{clock: c, window: window, refused: refused}
}

// Check implements Fence.
func (f *fence) Check() error {
	leading, age := f.state()
	if !leading {
		return ErrNotLeader
	}
	if age >= f.window {
		err := fmt.Errorf("%w: the last renewal of the Lease was accepted %s ago, the fence closes after %s",
			ErrFenced, age.Truncate(time.Millisecond), f.window)
		if f.refused != nil {
			f.refused(err)
		}
		return err
	}
	return nil
}

// open reports whether Check would pass, without reporting a refusal.
func (f *fence) open() bool {
	leading, age := f.state()
	return leading && age < f.window
}

// state returns whether this replica leads and the age of its last accepted
// renewal.
func (f *fence) state() (leading bool, age time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.leading, f.clock.Since(f.renewedAt)
}

// Term returns the Lease's leader transitions at this replica's last accepted
// renewal, and whether it leads. Two leaders never share a term, so a record
// that carries it says under which leadership it was made.
func (f *fence) Term() (int, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.term, f.leading
}

func (f *fence) renewed(sent time.Time, term int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if sent.After(f.renewedAt) {
		f.renewedAt, f.term = sent, term
	}
}

func (f *fence) setLeading(leading bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.leading = leading
	if !leading {
		f.renewedAt = time.Time{}
	}
}

// fencedLock is the Lease lock the elector uses: it records, on the fence,
// when it sent each write of this replica's holdership that the API server
// accepted. The time is taken before the request is sent, so the fence errs
// on the side of closing early.
type fencedLock struct {
	resourcelock.Interface
	fence *fence
}

func (l *fencedLock) Create(ctx context.Context, ler resourcelock.LeaderElectionRecord) error {
	sent := l.fence.clock.Now()
	if err := l.Interface.Create(ctx, ler); err != nil {
		return err
	}
	l.accepted(sent, ler)
	return nil
}

func (l *fencedLock) Update(ctx context.Context, ler resourcelock.LeaderElectionRecord) error {
	sent := l.fence.clock.Now()
	if err := l.Interface.Update(ctx, ler); err != nil {
		return err
	}
	l.accepted(sent, ler)
	return nil
}

func (l *fencedLock) accepted(sent time.Time, ler resourcelock.LeaderElectionRecord) {
	if ler.HolderIdentity == l.Identity() {
		l.fence.renewed(sent, ler.LeaderTransitions)
	}
}
