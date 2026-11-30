package leader

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	coordinationv1 "k8s.io/client-go/kubernetes/typed/coordination/v1"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"k8s.io/utils/clock"
)

// The election's timing when Config leaves it unset: client-go's defaults
// for core components. A follower takes over at the earliest 15s after the
// last renewal it saw; the leader's fence closes 10s after its last accepted
// renewal.
const (
	DefaultLeaseDuration = 15 * time.Second
	DefaultRenewDeadline = 10 * time.Second
	DefaultRetryPeriod   = 2 * time.Second
)

// Decision is a change in what a replica decided about its leadership.
type Decision string

// The decisions an elector reports.
const (
	// Acquired: this replica took the Lease and starts leading.
	Acquired Decision = "acquired"
	// Lost: this replica could not renew the Lease and stopped leading.
	Lost Decision = "lost"
	// Released: this replica shut down, stopped leading and gave the Lease
	// up.
	Released Decision = "released"
	// Fenced: the fence refused a call because the last accepted renewal
	// was too old.
	Fenced Decision = "fenced"
)

// Config configures an Elector.
type Config struct {
	// Client reaches the Lease.
	Client coordinationv1.LeasesGetter
	// Namespace and Name name the Lease.
	Namespace string
	Name      string
	// Identity is this replica's name as the Lease's holder. Every replica
	// needs a different one.
	Identity string

	// LeaseDuration, RenewDeadline and RetryPeriod are the election's timing;
	// zero takes the defaults above. LeaseDuration is whole seconds, as the
	// Lease records it. RenewDeadline + RetryPeriod must be less than
	// LeaseDuration, so a leader that cannot renew stops before a follower
	// can take over.
	LeaseDuration time.Duration
	RenewDeadline time.Duration
	RetryPeriod   time.Duration

	// Clock is what the fence measures the age of a renewal on; the real
	// clock when nil. Tests inject a fake one.
	Clock clock.PassiveClock

	// OnDecision, when set, is told about each decision, for metrics and
	// logs. It must not block.
	OnDecision func(d Decision, detail string)
}

// Elector campaigns for the Lease and runs the work it guards while this
// replica leads.
type Elector struct {
	cfg   Config
	fence *fence

	mu     sync.Mutex
	leader string
}

// New returns an Elector for cfg, with its defaults filled in.
func New(cfg Config) (*Elector, error) {
	if cfg.LeaseDuration == 0 {
		cfg.LeaseDuration = DefaultLeaseDuration
	}
	if cfg.RenewDeadline == 0 {
		cfg.RenewDeadline = DefaultRenewDeadline
	}
	if cfg.RetryPeriod == 0 {
		cfg.RetryPeriod = DefaultRetryPeriod
	}
	if cfg.Clock == nil {
		cfg.Clock = clock.RealClock{}
	}
	switch {
	case cfg.Client == nil:
		return nil, errors.New("leader election needs a Lease client")
	case cfg.Namespace == "" || cfg.Name == "":
		return nil, errors.New("leader election needs the Lease's namespace and name")
	case cfg.Identity == "":
		return nil, errors.New("leader election needs this replica's identity")
	case cfg.LeaseDuration < time.Second || cfg.LeaseDuration%time.Second != 0:
		// The Lease records its duration in whole seconds, and a follower
		// reads it from there: 1.5s would be taken over after 1s.
		return nil, fmt.Errorf("lease duration %s is not a whole number of seconds", cfg.LeaseDuration)
	case cfg.RenewDeadline+cfg.RetryPeriod >= cfg.LeaseDuration:
		return nil, fmt.Errorf("renew deadline %s plus retry period %s must be less than the lease duration %s",
			cfg.RenewDeadline, cfg.RetryPeriod, cfg.LeaseDuration)
	}
	e := &Elector{cfg: cfg}
	e.fence = newFence(cfg.Clock, cfg.RenewDeadline, func(err error) { e.decide(Fenced, err.Error()) })
	return e, nil
}

// Fence returns the fence an effectful call checks before it is made.
func (e *Elector) Fence() Fence { return e.fence }

// Term returns the Lease's leader transitions at this replica's last accepted
// renewal, and whether it leads.
func (e *Elector) Term() (int, bool) { return e.fence.Term() }

// Leader returns the identity of the last leader this replica observed.
func (e *Elector) Leader() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.leader
}

// Identity returns this replica's identity.
func (e *Elector) Identity() string { return e.cfg.Identity }

// Run campaigns for the Lease until ctx ends. Each time this replica takes
// the Lease, Run calls lead with a context that ends when it loses the Lease
// or ctx ends, and waits for lead to return before it campaigns again or
// releases the Lease.
func (e *Elector) Run(ctx context.Context, lead func(ctx context.Context)) {
	for ctx.Err() == nil {
		if err := e.term(ctx, lead); err != nil {
			e.decide(Lost, err.Error())
		}
	}
}

// term runs one campaign: acquire, lead until the Lease is lost or ctx ends,
// stop leading, and release the Lease if ctx ended. It returns an error when
// the Lease was lost or the election could not be set up.
func (e *Elector) term(ctx context.Context, lead func(ctx context.Context)) error {
	// electCtx outlives ctx until lead has returned, so the Lease is
	// released only once the work it guards has stopped.
	electCtx, stopElecting := context.WithCancel(context.WithoutCancel(ctx))
	defer stopElecting()
	t := &leaderTerm{ctx: ctx, stopElecting: stopElecting, fence: e.fence}

	lock := &fencedLock{
		Interface: &resourcelock.LeaseLock{
			LeaseMeta:  metav1.ObjectMeta{Namespace: e.cfg.Namespace, Name: e.cfg.Name},
			Client:     e.cfg.Client,
			LockConfig: resourcelock.ResourceLockConfig{Identity: e.cfg.Identity},
		},
		fence: e.fence,
	}
	le, err := leaderelection.NewLeaderElector(leaderelection.LeaderElectionConfig{
		Lock:            lock,
		Name:            e.cfg.Name,
		LeaseDuration:   e.cfg.LeaseDuration,
		RenewDeadline:   e.cfg.RenewDeadline,
		RetryPeriod:     e.cfg.RetryPeriod,
		ReleaseOnCancel: true,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(leadCtx context.Context) {
				t.lead(leadCtx, lead, func() { e.decide(Acquired, "") })
			},
			OnStoppedLeading: t.stopped,
			OnNewLeader: func(identity string) {
				e.mu.Lock()
				e.leader = identity
				e.mu.Unlock()
			},
		},
	})
	if err != nil {
		// Unreachable with the config New checked; wait for ctx rather than
		// spin.
		<-ctx.Done()
		return fmt.Errorf("failed to configure leader election: %w", err)
	}
	done := make(chan struct{})
	go t.watch(done)
	le.Run(electCtx)
	close(done)
	if t.end() {
		return errors.New("the Lease could not be renewed")
	}
	if ctx.Err() != nil {
		e.decide(Released, "")
	}
	return nil
}

func (e *Elector) decide(d Decision, detail string) {
	if e.cfg.OnDecision != nil {
		e.cfg.OnDecision(d, detail)
	}
}
