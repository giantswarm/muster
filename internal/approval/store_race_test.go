package approval

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

type callerKey struct{}

// pauseFor returns a hook that, for calls whose context names caller, says
// it arrived and waits for release.
func pauseFor(caller string, arrived, release chan struct{}) func(context.Context) {
	return func(ctx context.Context) {
		if ctx.Value(callerKey{}) == caller {
			close(arrived)
			<-release
		}
	}
}

// Two decisions overlap two consuming retries in the order Quentin named:
// D2 reads the request pending, D1 approves, R1 and R2 both find it, R1
// consumes it, D2 then writes its decision and R2 consumes. Exactly one
// retry may get the approval, and the late decision is refused.
func TestValkeyStore_LateSecondDecisionIsNoSecondApproval(t *testing.T) {
	store, _, _ := newValkeyStoreForTest(t)
	ctx := context.Background()
	request := newRequest(t, "r1", alice, "s1", map[string]any{"pr": 1.0})
	_, err := store.Create(ctx, request)
	require.NoError(t, err)

	d2Loaded, d2Release := make(chan struct{}), make(chan struct{})
	r2Found, r2Release := make(chan struct{}), make(chan struct{})
	store.decideLoaded = pauseFor("d2", d2Loaded, d2Release)
	store.consumeLoaded = pauseFor("r2", r2Found, r2Release)

	var wg sync.WaitGroup
	var d2Err, r2Err error
	var r2 *api.ApprovalRequest
	wg.Add(2)
	go func() {
		defer wg.Done()
		d2Err = store.Decide(context.WithValue(ctx, callerKey{}, "d2"), "r1", true, alice)
	}()
	<-d2Loaded
	require.NoError(t, store.Decide(ctx, "r1", true, alice)) // D1

	go func() {
		defer wg.Done()
		r2, r2Err = store.Consume(context.WithValue(ctx, callerKey{}, "r2"), request.BindingKey())
	}()
	<-r2Found
	r1, err := store.Consume(ctx, request.BindingKey())
	require.NoError(t, err)
	assert.Equal(t, api.ApprovalStatusApproved, r1.Status)

	close(d2Release)
	close(r2Release)
	wg.Wait()

	assert.ErrorIs(t, d2Err, api.ErrApprovalNotFound, "a decision after the consume decides nothing")
	if r2Err == nil {
		assert.NotEqual(t, api.ApprovalStatusApproved, r2.Status, "a second retry got the approval")
	} else {
		assert.ErrorIs(t, r2Err, api.ErrApprovalNotFound)
	}
}
