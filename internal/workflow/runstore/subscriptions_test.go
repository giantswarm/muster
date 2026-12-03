package runstore

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// boardSubscription is a subscription of org-a to a board's items.
func boardSubscription(t *testing.T, board string) *Subscription {
	t.Helper()
	starter := Starter{Kind: StarterPrincipal, Subject: "client:org-a", Namespace: "org-a"}
	key, args, err := SubscriptionKey("org-a", starter, "x_pro_board_item_changed", map[string]any{"board": board}, false)
	require.NoError(t, err)
	return &Subscription{Key: key, Namespace: "org-a", Event: "x_pro_board_item_changed", Arguments: args, Starter: starter}
}

// itemRun is a queued run of sdlc about subject.
func itemRun(subject string) *Run {
	run := newRun("org-a", "sdlc", StatusQueued, t0)
	run.Subject = subject
	return run
}

func testSubscribe(t *testing.T, s Store) {
	ctx := context.Background()
	a, again, other := boardSubscription(t, "b1"), boardSubscription(t, "b1"), boardSubscription(t, "b2")
	require.NoError(t, s.Subscribe(ctx, []*Subscription{a, other}, t0))
	require.NoError(t, s.Subscribe(ctx, []*Subscription{again}, t0.Add(time.Minute)))
	assert.NotEmpty(t, a.ID)
	assert.Equal(t, a.ID, again.ID, "one subscription per key")
	assert.NotEqual(t, a.ID, other.ID)
	assert.Equal(t, t0.Add(time.Minute), again.UsedAt)
	assert.Equal(t, SubscriptionUnobserved, a.Condition)
	assert.JSONEq(t, `{"board":"b1"}`, string(a.Arguments))
	assert.Equal(t, "client:org-a", again.Starter.Subject)

	claimed, err := s.ClaimSubscriptions(ctx, "replica-a", t0.Add(time.Minute), 30*time.Second, 1)
	require.NoError(t, err)
	require.Len(t, claimed, 1, "at most limit")
	more, err := s.ClaimSubscriptions(ctx, "replica-b", t0.Add(time.Minute), 30*time.Second, 10)
	require.NoError(t, err)
	require.Len(t, more, 1, "a leased subscription is not claimed again")
	assert.NotEqual(t, claimed[0].ID, more[0].ID)
	assert.Equal(t, "replica-b", more[0].LeaseOwner)
	expired, err := s.ClaimSubscriptions(ctx, "replica-c", t0.Add(2*time.Minute), 30*time.Second, 10)
	require.NoError(t, err)
	assert.Len(t, expired, 2, "an expired lease makes it due again")

	all, err := s.Subscriptions(ctx)
	require.NoError(t, err)
	assert.Len(t, all, 2)
}

func testDeliver(t *testing.T, s Store) {
	ctx := context.Background()
	sub := boardSubscription(t, "b1")
	require.NoError(t, s.Subscribe(ctx, []*Subscription{sub}, t0))
	waiting := newRun("org-a", "sdlc-change", StatusWaiting, t0)
	waiting.Subscriptions = []string{sub.ID}
	require.NoError(t, s.Create(ctx, waiting))
	_, err := s.Deliver(ctx, "replica-a", sub.ID, Settlement{})
	assert.ErrorIs(t, err, ErrLeaseLost, "only the lease holder delivers")
	claim := func(now time.Time) {
		claimed, err := s.ClaimSubscriptions(ctx, "replica-a", now, 30*time.Second, 1)
		require.NoError(t, err)
		require.Len(t, claimed, 1)
	}

	claim(t0)
	cursor := "c1"
	data := json.RawMessage(`{"subscription":"x","event":{"eventId":"e1"}}`)
	first, dup := itemRun("item-1"), itemRun("item-1")
	out, err := s.Deliver(ctx, "replica-a", sub.ID, Settlement{
		Cursor: &cursor, NextPoll: t0.Add(30 * time.Second), Success: true, At: t0.Add(time.Second), Condition: SubscriptionObserving,
		Deliveries: []Delivery{
			{EventID: "e1", Data: data, Starts: []Start{{Run: first}}},
			{EventID: "e2", Data: data, Starts: []Start{{Run: dup}}},
			{EventID: "e1", Data: data, Starts: []Start{{Run: itemRun("item-9")}}},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, 2, out.Occurrences, "a repeated eventId is delivered once")
	require.Len(t, out.Started, 1, "the second occurrence finds the open run of its subject")
	assert.Equal(t, first.ID, out.Started[0].ID)
	assert.Equal(t, 3, out.Received, "the open run and, twice, the waiting run receive")

	events, err := s.Events(ctx, EventFilter{RunID: first.ID})
	require.NoError(t, err)
	require.Len(t, events, 2, "the run started gets the occurrence that started it, then the next one")
	assert.Equal(t, EventDelivered, events[0].Type)
	assert.JSONEq(t, string(data), string(events[0].Data))
	_, err = s.Get(ctx, dup.ID)
	assert.ErrorIs(t, err, ErrNotFound)

	woken, err := s.Get(ctx, waiting.ID)
	require.NoError(t, err)
	require.NotNil(t, woken.WakeAt, "a waiting subscriber is woken")
	assert.Equal(t, t0.Add(time.Second), *woken.WakeAt)

	all, err := s.Subscriptions(ctx)
	require.NoError(t, err)
	require.Len(t, all, 1)
	settled := all[0]
	assert.Equal(t, "c1", *settled.Cursor)
	assert.Equal(t, t0.Add(30*time.Second), settled.NextPoll)
	assert.Equal(t, SubscriptionObserving, settled.Condition)
	assert.Equal(t, t0.Add(time.Second), *settled.Since)
	assert.Empty(t, settled.LeaseOwner, "the lease is given up")

	claim(t0.Add(time.Minute))
	_, err = s.Deliver(ctx, "replica-a", sub.ID, Settlement{Cursor: &cursor, NextPoll: t0.Add(2 * time.Minute), At: t0.Add(time.Minute),
		Condition: SubscriptionUnobserved, Reason: "unreachable"})
	require.NoError(t, err)
	all, err = s.Subscriptions(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, all[0].Failures)
	assert.Equal(t, "unreachable", all[0].Reason)
	assert.Equal(t, t0.Add(time.Second), *all[0].LastSuccess, "a failure keeps the last success")
}

func testDropSubscriptions(t *testing.T, s Store) {
	ctx := context.Background()
	unused, waitedOn, recent := boardSubscription(t, "b1"), boardSubscription(t, "b2"), boardSubscription(t, "b3")
	require.NoError(t, s.Subscribe(ctx, []*Subscription{unused, waitedOn}, t0))
	require.NoError(t, s.Subscribe(ctx, []*Subscription{recent}, t0.Add(time.Hour)))
	run := newRun("org-a", "sdlc", StatusWaiting, t0)
	run.Subscriptions = []string{waitedOn.ID}
	require.NoError(t, s.Create(ctx, run))

	dropped, err := s.DropSubscriptions(ctx, t0.Add(30*time.Minute))
	require.NoError(t, err)
	assert.Equal(t, 1, dropped)
	all, err := s.Subscriptions(ctx)
	require.NoError(t, err)
	var ids []string
	for _, sub := range all {
		ids = append(ids, sub.ID)
	}
	assert.ElementsMatch(t, []string{waitedOn.ID, recent.ID}, ids, "a subscription an open run waits on stays")
}

func TestSubscriptionKey(t *testing.T) {
	p := Starter{Kind: StarterPrincipal, Subject: "client:a", Namespace: "org-a"}
	k1, args, err := SubscriptionKey("org-a", p, "e", map[string]any{"b": 1, "a": "x"}, false)
	require.NoError(t, err)
	assert.Equal(t, `{"a":"x","b":1}`, string(args), "canonical arguments")
	k2, _, err := SubscriptionKey("org-a", p, "e", map[string]any{"a": "x", "b": 1}, false)
	require.NoError(t, err)
	assert.Equal(t, k1, k2)
	k3, _, err := SubscriptionKey("org-a", Starter{Kind: StarterPerson, Subject: "alice"}, "e", map[string]any{"a": "x", "b": 1}, false)
	require.NoError(t, err)
	assert.NotEqual(t, k1, k3, "who polls is part of the key")
	dry, dryArgs, err := SubscriptionKey("org-a", p, "e", map[string]any{"a": "x", "b": 1}, true)
	require.NoError(t, err)
	assert.NotEqual(t, k1, dry, "a dry Workflow's subscription subscribes apart from a live one's")
	assert.Equal(t, args, dryArgs, "with the same arguments")
}
