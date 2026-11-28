package leader

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	coordinationv1 "k8s.io/client-go/kubernetes/typed/coordination/v1"
)

// Short real timings: client-go's election runs on wall time.
const (
	testLease  = 2 * time.Second
	testRenew  = time.Second
	testRetry  = 100 * time.Millisecond
	eventually = 10 * time.Second
	tick       = 10 * time.Millisecond
)

// cuttable is a Lease client one replica uses: while cut, every request
// fails as if the API server were unreachable.
type cuttable struct {
	coordinationv1.LeasesGetter
	cut atomic.Bool
}

func (c *cuttable) Leases(namespace string) coordinationv1.LeaseInterface {
	return &cuttableLeases{LeaseInterface: c.LeasesGetter.Leases(namespace), cut: &c.cut}
}

type cuttableLeases struct {
	coordinationv1.LeaseInterface
	cut *atomic.Bool
}

var errUnreachable = errors.New("the API server is unreachable")

func (l *cuttableLeases) Get(ctx context.Context, name string, opts metav1.GetOptions) (*coordv1.Lease, error) {
	if l.cut.Load() {
		return nil, errUnreachable
	}
	return l.LeaseInterface.Get(ctx, name, opts)
}

func (l *cuttableLeases) Create(ctx context.Context, lease *coordv1.Lease, opts metav1.CreateOptions) (*coordv1.Lease, error) {
	if l.cut.Load() {
		return nil, errUnreachable
	}
	return l.LeaseInterface.Create(ctx, lease, opts)
}

func (l *cuttableLeases) Update(ctx context.Context, lease *coordv1.Lease, opts metav1.UpdateOptions) (*coordv1.Lease, error) {
	if l.cut.Load() {
		return nil, errUnreachable
	}
	return l.LeaseInterface.Update(ctx, lease, opts)
}

// replica is one elector under test and what it observed.
type replica struct {
	*Elector
	client *cuttable

	mu        sync.Mutex
	decisions []Decision
	leads     atomic.Int32
	leading   atomic.Bool
}

func (r *replica) record(d Decision, _ string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.decisions = append(r.decisions, d)
}

func (r *replica) saw(d Decision) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, x := range r.decisions {
		if x == d {
			return true
		}
	}
	return false
}

func newReplica(t *testing.T, cs *fake.Clientset, identity string) *replica {
	t.Helper()
	r := &replica{client: &cuttable{LeasesGetter: cs.CoordinationV1()}}
	e, err := New(Config{
		Client: r.client, Namespace: "muster", Name: "muster", Identity: identity,
		LeaseDuration: testLease, RenewDeadline: testRenew, RetryPeriod: testRetry,
		OnDecision: r.record,
	})
	require.NoError(t, err)
	r.Elector = e
	return r
}

// run starts r and returns a function that stops it and waits for Run to
// return. work runs while r leads; nil waits for its context.
func (r *replica) run(t *testing.T, work func(ctx context.Context)) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Run(ctx, func(ctx context.Context) {
			r.leads.Add(1)
			r.leading.Store(true)
			defer r.leading.Store(false)
			if work != nil {
				work(ctx)
				return
			}
			<-ctx.Done()
		})
	}()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(eventually):
				t.Error("the elector did not stop")
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

func lease(t *testing.T, cs *fake.Clientset) *coordv1.Lease {
	t.Helper()
	l, err := cs.CoordinationV1().Leases("muster").Get(context.Background(), "muster", metav1.GetOptions{})
	require.NoError(t, err)
	return l
}

func TestNewValidatesTheConfig(t *testing.T) {
	cs := fake.NewClientset()
	base := Config{Client: cs.CoordinationV1(), Namespace: "muster", Name: "muster", Identity: "a"}
	for name, mutate := range map[string]func(*Config){
		"no client":    func(c *Config) { c.Client = nil },
		"no namespace": func(c *Config) { c.Namespace = "" },
		"no name":      func(c *Config) { c.Name = "" },
		"no identity":  func(c *Config) { c.Identity = "" },
		"no margin": func(c *Config) {
			c.LeaseDuration, c.RenewDeadline, c.RetryPeriod = 10*time.Second, 9*time.Second, time.Second
		},
		"sub-second": func(c *Config) {
			c.LeaseDuration, c.RenewDeadline = 1500*time.Millisecond, 500*time.Millisecond
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := base
			mutate(&c)
			_, err := New(c)
			assert.Error(t, err)
		})
	}
	e, err := New(base)
	require.NoError(t, err)
	assert.Equal(t, DefaultLeaseDuration, e.cfg.LeaseDuration)
	assert.Equal(t, DefaultRenewDeadline, e.cfg.RenewDeadline)
	assert.Equal(t, DefaultRetryPeriod, e.cfg.RetryPeriod)
	assert.Equal(t, "a", e.Identity())
	assert.ErrorIs(t, e.Fence().Check(), ErrNotLeader)
}

func TestALoneReplicaLeadsAndReleasesOnShutdown(t *testing.T) {
	cs := fake.NewClientset()
	r := newReplica(t, cs, "replica-0")
	stop := r.run(t, nil)

	require.Eventually(t, r.leading.Load, eventually, tick)
	require.NoError(t, r.Fence().Check())
	assert.Equal(t, "replica-0", r.Leader())
	assert.Equal(t, "replica-0", *lease(t, cs).Spec.HolderIdentity)

	stop()
	assert.False(t, r.leading.Load(), "the work stopped before Run returned")
	assert.ErrorIs(t, r.Fence().Check(), ErrNotLeader)
	l := lease(t, cs)
	assert.Empty(t, *l.Spec.HolderIdentity, "the Lease is released once the work stopped")
	assert.True(t, r.saw(Acquired))
	assert.True(t, r.saw(Released))
	assert.False(t, r.saw(Lost))
}

func TestAFollowerWaitsAndTakesOverAReleasedLease(t *testing.T) {
	cs := fake.NewClientset()
	a, b := newReplica(t, cs, "replica-0"), newReplica(t, cs, "replica-1")
	stopA := a.run(t, nil)
	require.Eventually(t, a.leading.Load, eventually, tick)
	b.run(t, nil)
	require.Eventually(t, func() bool { return b.Leader() == "replica-0" }, eventually, tick)
	assert.ErrorIs(t, b.Fence().Check(), ErrNotLeader)
	assert.Zero(t, b.leads.Load())

	stopA()
	require.Eventually(t, b.leading.Load, eventually, tick)
	require.NoError(t, b.Fence().Check())
	assert.Equal(t, int32(1), *lease(t, cs).Spec.LeaseTransitions)
	assert.Equal(t, int32(1), b.leads.Load())
}

func TestACutOffLeaderIsFencedBeforeTheFollowerTakesOver(t *testing.T) {
	cs := fake.NewClientset()
	a, b := newReplica(t, cs, "replica-0"), newReplica(t, cs, "replica-1")
	a.run(t, nil)
	require.Eventually(t, a.leading.Load, eventually, tick)

	// b checks a's fence at the moment it starts leading.
	aFenceAtTakeover := make(chan error, 1)
	b.run(t, func(ctx context.Context) {
		aFenceAtTakeover <- a.Fence().Check()
		<-ctx.Done()
	})
	require.Eventually(t, func() bool { return b.Leader() == "replica-0" }, eventually, tick)

	a.client.cut.Store(true)
	select {
	case err := <-aFenceAtTakeover:
		require.Error(t, err, "the cut-off leader's fence was closed when the follower took over")
	case <-time.After(eventually):
		t.Fatal("the follower did not take over")
	}
	assert.ErrorIs(t, a.Fence().Check(), ErrNotLeader)

	require.Eventually(t, func() bool { return a.saw(Lost) }, eventually, tick)
	assert.False(t, a.leading.Load(), "the cut-off leader stopped its work")

	// Reconnected, it follows.
	a.client.cut.Store(false)
	require.Eventually(t, func() bool { return a.Leader() == "replica-1" }, eventually, tick)
	assert.ErrorIs(t, a.Fence().Check(), ErrNotLeader)
	assert.Equal(t, int32(1), a.leads.Load())
	assert.Equal(t, int32(1), *lease(t, cs).Spec.LeaseTransitions)
}

func TestLeaseLossWhenWorkReturnsBeforeStoppedCallback(t *testing.T) {
	replica := newReplica(t, fake.NewClientset(), "replica-0")
	term := &leaderTerm{ctx: t.Context(), fence: replica.fence, stopElecting: func() {}}
	leadCtx, loseLease := context.WithCancel(t.Context())
	defer loseLease()
	term.lead(leadCtx, func(ctx context.Context) {
		loseLease()
		<-ctx.Done()
	}, func() {})
	term.stopped()
	assert.True(t, term.end(), "the term lost its Lease while the caller was still running")
}

func TestWorkThatReturnsGivesTheLeaseUpAndIsStartedAgain(t *testing.T) {
	cs := fake.NewClientset()
	r := newReplica(t, cs, "replica-0")
	r.run(t, func(context.Context) {})
	require.Eventually(t, func() bool { return r.leads.Load() >= 2 }, eventually, tick)
	assert.False(t, r.saw(Lost), "returning work is not a lost Lease")
}
