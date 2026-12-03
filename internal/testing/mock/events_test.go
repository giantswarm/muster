package mock

import (
	"context"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

func scriptedMail() *mockEvents {
	return newMockEvents([]EventConfig{
		{
			Name:         "email.received",
			RetainedFrom: 1,
			PageSize:     2,
			Occurrences: []EventOccurrenceConfig{
				{ID: "e0", Data: map[string]interface{}{"from": "ops"}},
				{ID: "e1", Data: map[string]interface{}{"from": "ops", "size": 1}},
				{ID: "e2", Data: map[string]interface{}{"from": "dev"}},
				{ID: "e3", Data: map[string]interface{}{"from": "ops"}},
			},
		},
		{Name: "webhook.only", Delivery: []string{"webhook"}, NextPollMs: 500},
	})
}

func pollMail(t *testing.T, m *mockEvents, cursor *string, args map[string]any) *api.MCPEventPollResult {
	t.Helper()
	res, err := m.PollEvents(t.Context(), api.MCPEventPollRequest{Name: "email.received", Cursor: cursor, Arguments: args})
	require.NoError(t, err)
	return res
}

func ids(res *api.MCPEventPollResult) []string {
	var out []string
	for _, o := range res.Events {
		out = append(out, o.EventID)
	}
	return out
}

func TestMockEventsPollTheHistory(t *testing.T) {
	m := scriptedMail()
	c := func(s string) *string { return &s }

	now := pollMail(t, m, nil, nil)
	require.Empty(t, now.Events)
	require.Equal(t, "c4", *now.Cursor)
	require.Equal(t, int64(1000), *now.NextPollMs)

	page := pollMail(t, m, c("c1"), nil)
	require.Equal(t, []string{"e1", "e2"}, ids(page))
	require.True(t, page.HasMore)
	require.Equal(t, "c3", *page.Cursor)
	require.Equal(t, "c2", *page.Events[0].Cursor)
	require.Equal(t, "2026-01-01T00:00:01Z", page.Events[0].Timestamp)
	require.JSONEq(t, `{"from":"ops","size":1}`, string(page.Events[0].Data))

	rest := pollMail(t, m, page.Cursor, nil)
	require.Equal(t, []string{"e3"}, ids(rest))
	require.False(t, rest.HasMore)

	gap := pollMail(t, m, c("c0"), nil)
	require.True(t, gap.Truncated)
	require.Equal(t, []string{"e1", "e2"}, ids(gap))

	filtered := pollMail(t, m, c("c1"), map[string]any{"from": "ops", "size": float64(1)})
	require.Equal(t, []string{"e1"}, ids(filtered))
	require.Equal(t, "c4", *filtered.Cursor)

	ahead := pollMail(t, m, c("c9"), nil)
	require.Empty(t, ahead.Events)
	require.Equal(t, "c4", *ahead.Cursor)
}

func TestMockEventsRefusals(t *testing.T) {
	m := scriptedMail()
	bad := "nope"
	for _, tc := range []struct {
		req  api.MCPEventPollRequest
		code int
	}{
		{api.MCPEventPollRequest{Name: "unknown"}, api.MCPEventsNotFound},
		{api.MCPEventPollRequest{Name: "webhook.only"}, api.MCPEventsUnsupported},
		{api.MCPEventPollRequest{Name: "email.received", Cursor: &bad}, mcp.INVALID_PARAMS},
	} {
		_, err := m.PollEvents(t.Context(), tc.req)
		e, ok := api.AsMCPEventError(err)
		require.True(t, ok)
		require.Equal(t, tc.code, e.Code)
	}
	err := m.StreamEvents(t.Context(), api.MCPEventStreamRequest{Name: "webhook.only"}, nil)
	e, _ := api.AsMCPEventError(err)
	require.Equal(t, api.MCPEventsUnsupported, e.Code)
	require.Error(t, m.Emit("unknown", nil))

	list, err := m.ListEvents(t.Context(), "")
	require.NoError(t, err)
	require.Equal(t, []string{"poll", "push"}, list.Events[0].Delivery)
	require.Equal(t, []string{"webhook"}, list.Events[1].Delivery)
	require.JSONEq(t, `{"type":"object"}`, string(list.Events[0].InputSchema))
}

// streamSink hands the events of a stream to the test.
type streamSink struct {
	events chan api.MCPEventOccurrence
}

func (s streamSink) Active(api.MCPEventStreamActive) error    { return nil }
func (s streamSink) Event(o api.MCPEventOccurrence) error     { s.events <- o; return nil }
func (s streamSink) Heartbeat(*string) error                  { return nil }
func (s streamSink) Error(api.MCPEventError) error            { return nil }
func (s streamSink) next(t *testing.T) api.MCPEventOccurrence { t.Helper(); return <-s.events }

func TestMockEventsStreamWhatIsEmitted(t *testing.T) {
	m := scriptedMail()
	sink := streamSink{events: make(chan api.MCPEventOccurrence, 1)}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	cursor := "c3"
	go func() {
		done <- m.StreamEvents(ctx, api.MCPEventStreamRequest{Name: "email.received", Cursor: &cursor}, sink)
	}()
	require.Equal(t, "e3", sink.next(t).EventID)
	require.NoError(t, m.Emit("email.received", []EventOccurrenceConfig{{ID: "live", Data: map[string]interface{}{"from": "ops"}}}))
	live := sink.next(t)
	require.Equal(t, "live", live.EventID)
	require.Equal(t, "c5", *live.Cursor)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
}
