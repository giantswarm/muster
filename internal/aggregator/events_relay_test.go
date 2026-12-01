package aggregator

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	oauthstore "github.com/giantswarm/muster/v5/internal/oauth/store"
)

// relaySink records what a relayed stream hands the caller.
type relaySink struct {
	mu         sync.Mutex
	active     []api.MCPEventStreamActive
	heartbeats []*string
	errors     []api.MCPEventError
	received   []api.MCPEventOccurrence
	events     chan api.MCPEventOccurrence
}

func (s *relaySink) Active(a api.MCPEventStreamActive) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active = append(s.active, a)
	return nil
}

func (s *relaySink) Event(o api.MCPEventOccurrence) error {
	s.mu.Lock()
	s.received = append(s.received, o)
	s.mu.Unlock()
	if s.events != nil {
		s.events <- o
	}
	return nil
}

func (s *relaySink) Heartbeat(cursor *string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.heartbeats = append(s.heartbeats, cursor)
	return nil
}

func (s *relaySink) Error(e api.MCPEventError) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.errors = append(s.errors, e)
	return nil
}

func occurrence(id, cursor string) api.MCPEventOccurrence {
	return api.MCPEventOccurrence{EventID: id, Name: "email.received", Data: json.RawMessage(`{}`), Cursor: &cursor}
}

func fastRelayRetry(t *testing.T) {
	previous := eventRelayRetryMin
	eventRelayRetryMin = time.Millisecond
	t.Cleanup(func() { eventRelayRetryMin = previous })
}

func TestRelayReopensABrokenStreamFromTheLastCursor(t *testing.T) {
	fastRelayRetry(t)
	mail := &eventsBackend{types: []api.MCPEventType{eventType("email.received", "poll", "push")}}
	mail.stream = func(_ context.Context, n int, req api.MCPEventStreamRequest, sink api.MCPEventStreamSink) error {
		switch n {
		case 0:
			require.NoError(t, sink.Active(api.MCPEventStreamActive{Cursor: req.Cursor, HeartbeatMs: 1000}))
			require.NoError(t, sink.Event(occurrence("e1", "c1")))
			require.NoError(t, sink.Error(api.MCPEventError{Code: -32603, Message: "upstream 503"}))
			return errors.New("the connection dropped")
		case 1:
			// Reopened from where the relay left off: nothing new.
			require.NoError(t, sink.Active(api.MCPEventStreamActive{Cursor: req.Cursor, HeartbeatMs: 1000}))
			return nil // closed by the server
		case 2:
			// A gap: the caller is told.
			require.NoError(t, sink.Active(api.MCPEventStreamActive{Cursor: strPtr("c5"), Truncated: true, HeartbeatMs: 1000}))
			require.NoError(t, sink.Event(occurrence("e5", "c6")))
			require.NoError(t, sink.Heartbeat(strPtr("c7")))
			return api.NewMCPEventError(api.MCPEventsNotFound, "NotFound", map[string]any{"kind": "event"})
		}
		t.Fatalf("stream %d opened", n)
		return nil
	}
	a := eventsAggregator(t, map[string]*eventsBackend{"mail": mail}, nil)
	s := eventsService{a: a}
	sink := &relaySink{}
	maxAge := int64(60000)
	err := s.StreamEvents(t.Context(), api.MCPEventStreamRequest{Name: "x_mail_email.received", Cursor: strPtr("c0"), MaxAgeMs: &maxAge}, sink)

	e, ok := api.AsMCPEventError(err)
	require.True(t, ok)
	require.Equal(t, api.MCPEventsNotFound, e.Code, "the server's refusal ends the caller's stream")
	require.Len(t, mail.streams, 3)
	require.Equal(t, "email.received", mail.streams[0].Name)
	require.Equal(t, "c0", *mail.streams[0].Cursor)
	require.NotNil(t, mail.streams[0].MaxAgeMs)
	require.Equal(t, "c1", *mail.streams[1].Cursor, "reopened from the last cursor relayed")
	require.Nil(t, mail.streams[1].MaxAgeMs)
	require.Equal(t, "c1", *mail.streams[2].Cursor)

	require.Len(t, sink.active, 2, "a reopened stream's plain confirmation is not passed on; a gap is")
	require.True(t, sink.active[1].Truncated)
	require.Equal(t, []string{"e1", "e5"}, []string{sink.received[0].EventID, sink.received[1].EventID})
	for _, o := range sink.received {
		require.Equal(t, "x_mail_email.received", o.Name)
	}
	require.Equal(t, []*string{strPtr("c1"), strPtr("c7")}, sink.heartbeats, "the reopened stream's confirmation advanced the cursor")
	require.Equal(t, "upstream 503", sink.errors[0].Message)
}

func TestRelayRefusedBeforeConfirming(t *testing.T) {
	mail := &eventsBackend{types: []api.MCPEventType{eventType("email.received", "push")}}
	mail.stream = func(context.Context, int, api.MCPEventStreamRequest, api.MCPEventStreamSink) error {
		return api.NewMCPEventError(api.MCPEventsForbidden, "Forbidden", nil)
	}
	a := eventsAggregator(t, map[string]*eventsBackend{"mail": mail}, nil)
	sink := &relaySink{}
	err := eventsService{a: a}.StreamEvents(t.Context(), api.MCPEventStreamRequest{Name: "x_mail_email.received"}, sink)
	e, _ := api.AsMCPEventError(err)
	require.Equal(t, api.MCPEventsForbidden, e.Code)
	require.Empty(t, sink.active)
	require.Len(t, mail.streams, 1, "nothing to reopen")

	pollOnly := &eventsBackend{types: []api.MCPEventType{eventType("email.received", "poll")}}
	a = eventsAggregator(t, map[string]*eventsBackend{"mail": pollOnly}, nil)
	err = eventsService{a: a}.StreamEvents(t.Context(), api.MCPEventStreamRequest{Name: "x_mail_email.received"}, sink)
	e, _ = api.AsMCPEventError(err)
	require.Equal(t, api.MCPEventsUnsupported, e.Code, "an event type without push")
}

func TestRelayEndsWithTheCaller(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	mail := &eventsBackend{types: []api.MCPEventType{eventType("email.received", "push")}}
	mail.stream = func(_ context.Context, _ int, _ api.MCPEventStreamRequest, sink api.MCPEventStreamSink) error {
		require.NoError(t, sink.Active(api.MCPEventStreamActive{HeartbeatMs: 1000}))
		cancel()
		return context.Canceled
	}
	a := eventsAggregator(t, map[string]*eventsBackend{"mail": mail}, nil)
	err := eventsService{a: a}.StreamEvents(ctx, api.MCPEventStreamRequest{Name: "x_mail_email.received"}, &relaySink{})
	require.ErrorIs(t, err, context.Canceled)
	require.Len(t, mail.streams, 1)
}

func strPtr(s string) *string { return &s }

// A per-user server's events are the session's: listed, polled and streamed
// through the session's own connection, and a stream ends when the session
// loses its access to the server.
func TestPerUserServerEventsAreTheSessions(t *testing.T) {
	a := newTestAggregatorWithPool(t)
	require.NoError(t, a.registry.RegisterPendingAuth(PendingAuthRegistration{
		ServerRegistration: ServerRegistration{Name: "inbox", ToolPrefix: "inbox"},
		URL:                "https://inbox.example.com/mcp",
		AuthInfo:           &AuthInfo{Issuer: "https://dex.example.com", Scope: "openid"},
	}))
	ctx := readContext(readSession)
	require.NoError(t, a.capabilityStore.Set(ctx, readSession, "inbox", &oauthstore.Capabilities{}))
	require.NoError(t, a.authStore.MarkAuthenticated(ctx, readSession, "inbox"))
	streaming := make(chan struct{})
	inbox := &eventsBackend{types: []api.MCPEventType{eventType("email.received", "poll", "push")}}
	inbox.stream = func(ctx context.Context, _ int, _ api.MCPEventStreamRequest, sink api.MCPEventStreamSink) error {
		require.NoError(t, sink.Active(api.MCPEventStreamActive{HeartbeatMs: 1000}))
		close(streaming)
		<-ctx.Done()
		return ctx.Err()
	}
	a.connPool.Put(readSession, "inbox", inbox)
	s := eventsService{a: a}

	list, err := s.ListEvents(ctx, "")
	require.NoError(t, err)
	require.Len(t, list.Events, 1)
	require.Equal(t, "x_inbox_email.received", list.Events[0].Name)
	other, err := s.ListEvents(readContext("session-2"), "")
	require.NoError(t, err)
	require.Empty(t, other.Events, "a session not connected to the server lists none of its events")

	_, err = s.PollEvents(ctx, api.MCPEventPollRequest{Name: "x_inbox_email.received"})
	require.NoError(t, err)
	require.Equal(t, "email.received", inbox.polls[0].Name)
	_, err = s.PollEvents(readContext("session-2"), api.MCPEventPollRequest{Name: "x_inbox_email.received"})
	e, _ := api.AsMCPEventError(err)
	require.Equal(t, api.MCPEventsForbidden, e.Code, "a session not signed in to the server")

	done := make(chan error, 1)
	go func() {
		done <- s.StreamEvents(ctx, api.MCPEventStreamRequest{Name: "x_inbox_email.received"}, &relaySink{})
	}()
	<-streaming
	require.NoError(t, a.authStore.RevokeSession(ctx, readSession))
	a.connPool.Evict(readSession, "inbox")
	e, ok := api.AsMCPEventError(<-done)
	require.True(t, ok)
	require.Equal(t, api.MCPEventsForbidden, e.Code, "the session's lost access ends the stream")
}

func TestRecheckEndsAStreamOfAServerTheCallerNoLongerSees(t *testing.T) {
	useVisibility(t, api.ServersOfNamespacesVisible("muster", []string{"org-a"}))

	ctx, revoke := context.WithCancel(t.Context())
	recheckEventAccess(ctx, &ServerInfo{Name: "org-b/mail"}, revoke, time.Millisecond)
	require.Error(t, ctx.Err(), "revoked")

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		recheckEventAccess(ctx, &ServerInfo{Name: "org-a/mail"}, func() { t.Error("revoked a server the caller sees") }, time.Millisecond)
		close(done)
	}()
	cancel()
	<-done
}
