package mcpevents

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	clocktesting "k8s.io/utils/clock/testing"

	"github.com/giantswarm/muster/v5/internal/api"
)

// scriptedPolls answers each poll with the next scripted answer and
// records the requests; past the script, polls block until ctx ends.
type scriptedPolls struct {
	mu       sync.Mutex
	answers  []func(api.MCPEventPollRequest) (*api.MCPEventPollResult, error)
	requests []api.MCPEventPollRequest
	polled   chan struct{}
}

func (s *scriptedPolls) poll(ctx context.Context, req api.MCPEventPollRequest) (*api.MCPEventPollResult, error) {
	s.mu.Lock()
	s.requests = append(s.requests, req)
	var answer func(api.MCPEventPollRequest) (*api.MCPEventPollResult, error)
	if len(s.answers) > 0 {
		answer, s.answers = s.answers[0], s.answers[1:]
	}
	s.mu.Unlock()
	s.polled <- struct{}{}
	if answer == nil {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return answer(req)
}

func (s *scriptedPolls) sent() []api.MCPEventPollRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]api.MCPEventPollRequest(nil), s.requests...)
}

func str(s string) *string { return &s }

func page(cursor string, ids ...string) func(api.MCPEventPollRequest) (*api.MCPEventPollResult, error) {
	return func(api.MCPEventPollRequest) (*api.MCPEventPollResult, error) {
		res := &api.MCPEventPollResult{Cursor: str(cursor)}
		for _, id := range ids {
			res.Events = append(res.Events, api.MCPEventOccurrence{EventID: id, Cursor: str("after-" + id)})
		}
		return res, nil
	}
}

func TestPollStreamPushesWhatItsPollsFind(t *testing.T) {
	clk := clocktesting.NewFakeClock(time.Now())
	next := int64(10000)
	polls := &scriptedPolls{polled: make(chan struct{}, 16), answers: []func(api.MCPEventPollRequest) (*api.MCPEventPollResult, error){
		// The subscription: replay from c0, more to come at once.
		func(api.MCPEventPollRequest) (*api.MCPEventPollResult, error) {
			return &api.MCPEventPollResult{Events: []api.MCPEventOccurrence{{EventID: "e1"}}, Cursor: str("c1"), HasMore: true}, nil
		},
		// Drained; the next poll after the recommended interval.
		func(api.MCPEventPollRequest) (*api.MCPEventPollResult, error) {
			return &api.MCPEventPollResult{Events: []api.MCPEventOccurrence{{EventID: "e2", Cursor: str("c2")}}, Cursor: str("c2"), NextPollMs: &next}, nil
		},
		// Woken: nothing new, but the position advanced.
		page("c3"),
		// A transient failure.
		func(api.MCPEventPollRequest) (*api.MCPEventPollResult, error) {
			return nil, errors.New("upstream 503")
		},
		// A gap.
		func(api.MCPEventPollRequest) (*api.MCPEventPollResult, error) {
			return &api.MCPEventPollResult{Cursor: str("c9"), Truncated: true}, nil
		},
		// The subscription is gone.
		func(api.MCPEventPollRequest) (*api.MCPEventPollResult, error) {
			return nil, api.NewMCPEventError(api.MCPEventsNotFound, "gone", nil)
		},
	}}
	sink := &recordingSink{}
	wake := make(chan struct{}, 1)
	heartbeat := int64(5000)
	done := make(chan error, 1)
	go func() {
		done <- PollStream(t.Context(), api.MCPEventStreamRequest{Name: "n", Cursor: str("c0"), MaxAgeMs: &heartbeat, HeartbeatMs: &heartbeat}, polls.poll, wake, sink, PollStreamOptions{Clock: clk})
	}()
	<-polls.polled // the subscription
	<-polls.polled // more to come: polled at once
	wake <- struct{}{}
	<-polls.polled // woken before nextPollMs passed
	for range 3 {
		// The default interval: no recommendation after these.
		require.Eventually(t, clk.HasWaiters, 5*time.Second, time.Millisecond)
		clk.Step(5 * time.Second)
		<-polls.polled
	}
	e, ok := api.AsMCPEventError(<-done)
	require.True(t, ok)
	require.Equal(t, api.MCPEventsNotFound, e.Code)

	sent := polls.sent()
	require.Equal(t, "c0", *sent[0].Cursor)
	require.NotNil(t, sent[0].MaxAgeMs, "maxAgeMs bounds the first replay")
	require.Nil(t, sent[1].MaxAgeMs)
	for i, cursor := range []string{"c1", "c2", "c3", "c3", "c9"} {
		require.Equal(t, cursor, *sent[i+1].Cursor)
	}
	require.Len(t, sink.active, 2)
	require.Equal(t, "c0", *sink.active[0].Cursor, "events follow: the start is where the client asked")
	require.Equal(t, int64(5000), sink.active[0].HeartbeatMs)
	require.False(t, sink.active[0].Truncated)
	require.Equal(t, "c9", *sink.active[1].Cursor)
	require.True(t, sink.active[1].Truncated, "a gap restarts the subscription")
	require.Len(t, sink.events, 2)
	require.Equal(t, "c1", *sink.events[0].Cursor, "the last event of a page gets the page's cursor")
	require.Equal(t, "c2", *sink.events[1].Cursor)
	require.Len(t, sink.heartbeats, 1)
	require.Equal(t, "c3", *sink.heartbeats[0])
	require.Len(t, sink.errors, 1)
	require.Equal(t, mcp.INTERNAL_ERROR, sink.errors[0].Code)
}

func TestPollStreamFromNow(t *testing.T) {
	polls := &scriptedPolls{polled: make(chan struct{}, 4), answers: []func(api.MCPEventPollRequest) (*api.MCPEventPollResult, error){page("head")}}
	sink := &recordingSink{}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- PollStream(ctx, api.MCPEventStreamRequest{Name: "n"}, polls.poll, nil, sink, PollStreamOptions{PollInterval: time.Hour})
	}()
	<-polls.polled
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	require.Equal(t, "head", *sink.active[0].Cursor)
	require.Equal(t, int64(30000), sink.active[0].HeartbeatMs)
	require.Nil(t, polls.sent()[0].Cursor)
}

func TestPollWait(t *testing.T) {
	ms := func(v int64) *int64 { return &v }
	require.Equal(t, time.Second, pollWait(&api.MCPEventPollResult{NextPollMs: ms(10)}, PollStreamOptions{}), "a tight loop is floored")
	require.Equal(t, 3*time.Second, pollWait(&api.MCPEventPollResult{NextPollMs: ms(3000)}, PollStreamOptions{}))
	require.Equal(t, 2*time.Second, pollWait(&api.MCPEventPollResult{}, PollStreamOptions{PollInterval: 2 * time.Second}))
	require.Equal(t, 5*time.Second, pollWait(&api.MCPEventPollResult{}, PollStreamOptions{}))
	require.True(t, sameCursor(nil, nil))
	require.False(t, sameCursor(str("a"), nil))
}

func TestPollStreamSubscriptionRefused(t *testing.T) {
	polls := &scriptedPolls{polled: make(chan struct{}, 1), answers: []func(api.MCPEventPollRequest) (*api.MCPEventPollResult, error){
		func(api.MCPEventPollRequest) (*api.MCPEventPollResult, error) {
			return nil, api.NewMCPEventError(mcp.INVALID_PARAMS, "bad", nil)
		},
	}}
	sink := &recordingSink{}
	err := PollStream(t.Context(), api.MCPEventStreamRequest{Name: "n"}, polls.poll, nil, sink, PollStreamOptions{})
	e, ok := api.AsMCPEventError(err)
	require.True(t, ok)
	require.Equal(t, mcp.INVALID_PARAMS, e.Code)
	require.Empty(t, sink.active)
}
