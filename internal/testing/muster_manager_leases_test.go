package testing

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// pastDeadline is a context whose deadline has passed while its Done channel
// is still open: the moment client-go's rate limiter refuses a request
// because waiting for it would outlast the deadline.
type pastDeadline struct{ context.Context }

func (pastDeadline) Deadline() (time.Time, bool) { return time.Now().Add(-time.Millisecond), true }

var errLimiterRefused = errors.New("client rate limiter Wait returned an error: rate: Wait(n=1) would exceed context deadline")

func TestLeaseReadErrorEndsTheWaitOnceTheContextHasEnded(t *testing.T) {
	require.Equal(t, errLimiterRefused, leaseReadError(context.Background(), "stopped waiting", errLimiterRefused),
		"a read that fails while the context runs is the wait's error")

	err := leaseReadError(pastDeadline{context.Background()}, "stopped waiting", errLimiterRefused)
	require.ErrorIs(t, err, context.DeadlineExceeded, "a read refused past the deadline stops the wait at the deadline")
	require.ErrorIs(t, err, errLimiterRefused, "the refused read stays in the chain")
	require.EqualError(t, err, "stopped waiting: context deadline exceeded (last read: "+errLimiterRefused.Error()+")")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, leaseReadError(ctx, "stopped waiting", errLimiterRefused), context.Canceled)
}

func TestAwaitLeaseHolderStopsAtTheDeadlineWhenTheLastReadIsRefused(t *testing.T) {
	refusing := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return errLimiterRefused
		},
	}).Build()
	m := &musterInstanceManager{controlPlane: &controlPlane{client: refusing}}

	err := m.awaitLeaseHolder(pastDeadline{context.Background()}, "ns", DefaultLeaderLease, "replica-9", nil)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorIs(t, err, errLimiterRefused)
	require.ErrorContains(t, err, "stopped waiting for replica-9 to hold Lease "+DefaultLeaderLease)

	err = m.awaitLeaseHolder(context.Background(), "ns", DefaultLeaderLease, "replica-9", nil)
	require.ErrorIs(t, err, errLimiterRefused)
	require.NotErrorIs(t, err, context.DeadlineExceeded, "a refused read before the deadline is the read's error")
}

func TestLeaderLossStopsAtTheDeadlineWhenTheLastReadIsRefused(t *testing.T) {
	lease := &scriptedLease{found: true, before: "replica-0", after: []string{"replica-0"}}
	restarted := false
	_, _, err := leaderLoss{
		lease: "muster", timeout: time.Minute, poll: time.Millisecond,
		holder: func(ctx context.Context) (string, bool, error) {
			if lease.killed {
				return "", false, errLimiterRefused
			}
			return lease.holder(ctx)
		},
		kill:    func(context.Context, string) error { lease.killed = true; return nil },
		restart: func(context.Context, string) error { restarted = true; return nil },
	}.run(pastDeadline{context.Background()})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "stopped waiting for another replica to take Lease muster")
	require.True(t, restarted, "the killed replica comes back when the wait stops")
}
