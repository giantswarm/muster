package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	testingclock "k8s.io/utils/clock/testing"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
)

// PrincipalOf and Namespaces complete principals: org-a has one.
func (principals) PrincipalOf(namespace string) (api.OrganizationPrincipal, bool) {
	if namespace != "org-a" {
		return api.OrganizationPrincipal{}, false
	}
	return api.OrganizationPrincipal{Namespace: namespace, ClientID: "org-a"}, true
}

func (principals) Namespaces() []string { return []string{"org-a"} }

// fakePoller answers each poll with what next returns, and records the
// polls.
type fakePoller struct {
	mu    sync.Mutex
	polls []api.MCPEventPollRequest
	as    []string
	next  func(req api.MCPEventPollRequest) (*api.MCPEventPollResult, error)
}

func (p *fakePoller) PollMCPEvents(ctx context.Context, req api.MCPEventPollRequest) (*api.MCPEventPollResult, error) {
	principal, _ := api.OrganizationPrincipalFromContext(ctx)
	p.mu.Lock()
	p.polls = append(p.polls, req)
	p.as = append(p.as, principal.Subject())
	p.mu.Unlock()
	return p.next(req)
}

// occurrence is an occurrence of x_board_item_changed.
func occurrence(id, key, status string) api.MCPEventOccurrence {
	data, _ := json.Marshal(map[string]string{"key": key, "status": status})
	return api.MCPEventOccurrence{EventID: id, Name: "x_board_item_changed", Timestamp: "2026-12-01T10:00:00Z", Data: data}
}

// boardWorkflow starts a run per board item that is not done, one open
// run per item; each waits for its signal "done".
func boardWorkflow() api.Workflow {
	return api.Workflow{
		Name:      "sdlc",
		Namespace: "org-a",
		Args:      map[string]api.ArgDefinition{"item": {Type: "string", Required: true}},
		Subscriptions: []api.WorkflowSubscription{{
			Event: "x_board_item_changed", Arguments: map[string]interface{}{"board": "b1"},
			When: `{{ ne .event.data.status "Done" }}`, Subject: "{{ .event.data.key }}",
			Args: map[string]interface{}{"item": "{{ .event.data.key }}"},
		}},
		Steps: []api.WorkflowStep{{ID: "review", Wait: &api.WorkflowWait{Signal: "done", Timeout: "24h"}}},
	}
}

// subscribedReplica is a replica whose Workflows are workflows, with org-a's
// principal and poller registered.
func subscribedReplica(t *testing.T, store runstore.Store, clk *testingclock.FakeClock, poller *fakePoller, workflows ...api.Workflow) *driver {
	t.Helper()
	api.RegisterOrganizationPrincipals(principals{})
	api.RegisterMCPEventPoller(poller)
	t.Cleanup(func() {
		api.RegisterOrganizationPrincipals(nil)
		api.RegisterMCPEventPoller(nil)
	})
	d := testReplica(t, store, clk, &recordingCaller{}, nil)
	d.cfg.workflows = func(context.Context) ([]api.Workflow, map[string]error) { return workflows, nil }
	d.cfg.namespaces = func(context.Context) []string { return []string{"muster", "org-a"} }
	return d
}

// tick reads the Workflows, polls the due subscriptions and waits for the
// polls.
func tick(d *driver) {
	d.subs.tick(context.Background())
	d.subs.polls.Wait()
}

func TestOnStartsOneRunPerSubjectFromItsSubscription(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	cursor := "c1"
	answers := [][]api.MCPEventOccurrence{
		{occurrence("e1", "A", "Up Next"), occurrence("e2", "A", "Up Next"), occurrence("e3", "B", "Done"), occurrence("e1", "A", "Up Next")},
		{occurrence("e4", "A", "Up Next")},
	}
	poller := &fakePoller{next: func(api.MCPEventPollRequest) (*api.MCPEventPollResult, error) {
		next := int64(60000)
		events := answers[0]
		answers = answers[1:]
		return &api.MCPEventPollResult{Events: events, Cursor: &cursor, NextPollMs: &next}, nil
	}}
	d := subscribedReplica(t, store, clk, poller, boardWorkflow())
	ctx := context.Background()

	tick(d)
	require.Len(t, poller.polls, 1)
	assert.Equal(t, "x_board_item_changed", poller.polls[0].Name)
	assert.Equal(t, map[string]any{"board": "b1"}, poller.polls[0].Arguments)
	assert.Nil(t, poller.polls[0].Cursor, "the first poll starts from the subscription's making")
	require.NotNil(t, poller.polls[0].MaxAgeMs)
	assert.Equal(t, "client:org-a", poller.as[0], "polled as the namespace's principal")

	page, err := store.List(ctx, runstore.ListOptions{Namespaces: []string{"org-a"}})
	require.NoError(t, err)
	require.Len(t, page.Runs, 1, "one run for item A: e2 finds it open, e3 is done, e1 came before")
	first := keptRun(t, store, page.Runs[0].ID)
	assert.Equal(t, "A", first.Subject)
	assert.Equal(t, "org-a", first.Namespace)
	assert.Equal(t, runstore.Starter{Kind: runstore.StarterPrincipal, Subject: "client:org-a", Namespace: "org-a"}, first.Starter)
	assert.JSONEq(t, `{"item":"A"}`, string(first.Input))
	assert.Equal(t, []runstore.EventType{runstore.EventDelivered, runstore.EventDelivered}, eventTypes(t, store, first.ID),
		"the run gets the occurrence that started it and the next one of its subject")

	subs, err := store.Subscriptions(ctx)
	require.NoError(t, err)
	require.Len(t, subs, 1)
	assert.Equal(t, runstore.SubscriptionObserving, subs[0].Condition)
	assert.Equal(t, "c1", *subs[0].Cursor)
	assert.False(t, subs[0].NextPoll.Before(driverT0.Add(54*time.Second)), "the server paces the polls")

	settle(t, d)
	_, err = d.signal(ctx, &api.SignalWorkflowRunRequest{RunID: first.ID, Name: "done"})
	require.NoError(t, err)
	settle(t, d)
	assert.Equal(t, runstore.StatusCompleted, keptRun(t, store, first.ID).Status)

	clk.Step(2 * time.Minute)
	tick(d)
	require.Len(t, poller.polls, 2)
	assert.Equal(t, "c1", *poller.polls[1].Cursor, "a poll goes on from the cursor")
	page, err = store.List(ctx, runstore.ListOptions{Namespaces: []string{"org-a"}})
	require.NoError(t, err)
	assert.Len(t, page.Runs, 2, "a new occurrence after the run ended starts another")
}

func TestSubscriptionPollsThatFailOrLoseOccurrences(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	fail := true
	poller := &fakePoller{next: func(api.MCPEventPollRequest) (*api.MCPEventPollResult, error) {
		if fail {
			return nil, errors.New("the server is unreachable")
		}
		cursor := "c9"
		return &api.MCPEventPollResult{Events: []api.MCPEventOccurrence{}, Cursor: &cursor, Truncated: true}, nil
	}}
	d := subscribedReplica(t, store, clk, poller, boardWorkflow())

	tick(d)
	subs, err := store.Subscriptions(context.Background())
	require.NoError(t, err)
	require.Len(t, subs, 1)
	assert.Equal(t, runstore.SubscriptionUnobserved, subs[0].Condition)
	assert.Equal(t, "the server is unreachable", subs[0].Reason)
	assert.Equal(t, driverT0.Add(pollBackoff), subs[0].NextPoll, "a failure backs off")

	fail = false
	clk.Step(pollBackoff)
	tick(d)
	subs, err = store.Subscriptions(context.Background())
	require.NoError(t, err)
	assert.Equal(t, runstore.SubscriptionGap, subs[0].Condition, "a truncated poll leaves a gap, and polling goes on")
	assert.Equal(t, "c9", *subs[0].Cursor)
}

func TestOnOutsideAnOrganizationSubscribesToNothing(t *testing.T) {
	store, clk := runstore.NewMemory(), testingclock.NewFakeClock(driverT0)
	wf := boardWorkflow()
	wf.Namespace = "elsewhere"
	d := subscribedReplica(t, store, clk, &fakePoller{}, wf)
	tick(d)
	subs, err := store.Subscriptions(context.Background())
	require.NoError(t, err)
	assert.Empty(t, subs)
}

func TestPollInterval(t *testing.T) {
	ms := func(n int64) *int64 { return &n }
	for _, tt := range []struct {
		next *int64
		want time.Duration
	}{{nil, defaultPollInterval}, {ms(10), minPollInterval}, {ms(3_600_000), maxPollInterval}, {ms(5000), 5 * time.Second}} {
		got := pollInterval(tt.next)
		assert.InDelta(t, float64(tt.want), float64(got), float64(tt.want)/10+1)
	}
	assert.Equal(t, pollBackoff, backoff(1))
	assert.Equal(t, 4*pollBackoff, backoff(3))
	assert.Equal(t, maxPollInterval, backoff(30))
	assert.Equal(t, "e1", eventID(api.MCPEventOccurrence{EventID: "e1"}))
	assert.Contains(t, eventID(api.MCPEventOccurrence{Name: "x"}), "sha256:")
}

func TestASubscriptionWhoseWorkflowsCannotBeReadIsHeldWhereItWas(t *testing.T) {
	eachStore(t, func(t *testing.T, store runstore.Store) {
		clk, ctx := testingclock.NewFakeClock(driverT0), context.Background()
		c1, c2 := "c1", "c2"
		poller := &fakePoller{next: func(req api.MCPEventPollRequest) (*api.MCPEventPollResult, error) {
			switch {
			case req.Cursor == nil:
				return &api.MCPEventPollResult{Events: []api.MCPEventOccurrence{}, Cursor: &c1}, nil
			case *req.Cursor == c1:
				return &api.MCPEventPollResult{Events: []api.MCPEventOccurrence{occurrence("e1", "A", "Up Next")}, Cursor: &c2}, nil
			}
			return &api.MCPEventPollResult{Events: []api.MCPEventOccurrence{}, Cursor: &c2}, nil
		}}
		d := subscribedReplica(t, store, clk, poller)
		var listErr error
		d.cfg.workflows = func(context.Context) ([]api.Workflow, map[string]error) {
			if listErr != nil {
				return nil, map[string]error{"org-a": listErr}
			}
			return []api.Workflow{boardWorkflow()}, nil
		}
		subscription := func() *runstore.Subscription {
			subs, err := store.Subscriptions(ctx)
			require.NoError(t, err)
			require.Len(t, subs, 1)
			return subs[0]
		}
		tick(d)
		require.Len(t, poller.polls, 1)

		listErr = errors.New("the API server is unreachable")
		clk.Step(2 * time.Minute)
		tick(d)
		assert.Len(t, poller.polls, 1, "not polled while which runs its occurrences start is not known")
		held := subscription()
		assert.Equal(t, c1, *held.Cursor, "its cursor stays where it was")
		assert.Equal(t, runstore.SubscriptionUnobserved, held.Condition)
		assert.Contains(t, held.Reason, "the Workflows of namespace org-a could not be read")
		assert.Contains(t, held.Reason, "the API server is unreachable")

		listErr = nil
		clk.Step(2 * time.Minute)
		tick(d)
		require.Len(t, poller.polls, 2)
		assert.Equal(t, c1, *poller.polls[1].Cursor)
		page, err := store.List(ctx, runstore.ListOptions{Namespaces: []string{"org-a"}})
		require.NoError(t, err)
		require.Len(t, page.Runs, 1, "the occurrence starts its run once the Workflows are read")
		assert.Equal(t, "A", page.Runs[0].Subject)
		assert.Equal(t, runstore.SubscriptionObserving, subscription().Condition)
	})
}
