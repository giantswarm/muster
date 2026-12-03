package aggregator

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/config"
	internalmcp "github.com/giantswarm/muster/v5/internal/mcpserver"
)

// eventsBackend is a backend connection that speaks the events extension.
type eventsBackend struct {
	mockMCPClient
	mu      sync.Mutex
	types   []api.MCPEventType
	polls   []api.MCPEventPollRequest
	pollErr error
	streams []api.MCPEventStreamRequest
	// stream answers the n-th events/stream (from 0).
	stream func(ctx context.Context, n int, req api.MCPEventStreamRequest, sink api.MCPEventStreamSink) error
}

func (b *eventsBackend) SupportsEvents() (bool, bool) { return b.types != nil, false }

func (b *eventsBackend) ListEvents(context.Context) ([]api.MCPEventType, error) {
	if b.types == nil {
		return nil, internalmcp.ErrEventsUnsupported
	}
	return b.types, nil
}

func (b *eventsBackend) PollEventsTyped(_ context.Context, req api.MCPEventPollRequest) (*api.MCPEventPollResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.polls = append(b.polls, req)
	if b.pollErr != nil {
		return nil, b.pollErr
	}
	cursor := "c1"
	next := int64(30000)
	return &api.MCPEventPollResult{
		Events:     []api.MCPEventOccurrence{{EventID: "e1", Name: req.Name, Data: json.RawMessage(`{"n":12345678901234567890}`)}},
		Cursor:     &cursor,
		NextPollMs: &next,
		Meta:       map[string]any{"io.modelcontextprotocol/serverInfo": map[string]any{"name": "mail"}, "com.example/quota": 3},
	}, nil
}

func (b *eventsBackend) StreamEvents(ctx context.Context, req api.MCPEventStreamRequest, sink api.MCPEventStreamSink) error {
	b.mu.Lock()
	n := len(b.streams)
	b.streams = append(b.streams, req)
	b.mu.Unlock()
	return b.stream(ctx, n, req, sink)
}

func eventType(name string, delivery ...string) api.MCPEventType {
	return api.MCPEventType{Name: name, Delivery: delivery, InputSchema: json.RawMessage(`{"type":"object"}`)}
}

// eventsAggregator registers backends: name -> event types (nil: no
// extension), with the given tool prefixes.
func eventsAggregator(t *testing.T, backends map[string]*eventsBackend, prefixes map[string]string) *AggregatorServer {
	t.Helper()
	a := bareAggregator()
	a.config.Transport = config.MCPTransportStreamableHTTP
	for name, backend := range backends {
		namespace, _ := api.SplitMCPServerKey(name)
		require.NoError(t, a.registry.Register(t.Context(), ServerRegistration{Name: name, Namespace: namespace, ToolPrefix: prefixes[name]}, backend))
	}
	return a
}

// sourceStub is a source of muster's own events.
type sourceStub struct {
	wake chan struct{}
}

func (s *sourceStub) ListEventTypes(context.Context) ([]api.MCPEventType, error) {
	return []api.MCPEventType{eventType("muster.run.ended", "poll", "push", "webhook")}, nil
}

func (s *sourceStub) PollEvents(_ context.Context, req api.MCPEventPollRequest) (*api.MCPEventPollResult, error) {
	cursor := "r1"
	return &api.MCPEventPollResult{Events: []api.MCPEventOccurrence{{EventID: "run-1", Name: req.Name, Data: json.RawMessage(`{}`), Cursor: &cursor}}, Cursor: &cursor}, nil
}

func (s *sourceStub) WatchEvents(context.Context, string, map[string]any) <-chan struct{} {
	return s.wake
}

func registerSource(t *testing.T, source api.MCPEventSource) {
	api.RegisterMCPEventSource("test", source)
	t.Cleanup(func() { api.RegisterMCPEventSource("test", nil) })
}

func TestListEventsNamesThemLikeTheServersTools(t *testing.T) {
	registerSource(t, &sourceStub{})
	a := eventsAggregator(t, map[string]*eventsBackend{
		"mail":          {types: []api.MCPEventType{eventType("email.received", "poll", "push")}},
		"pager-backend": {types: []api.MCPEventType{eventType("incident.created", "webhook", "push"), eventType("hook.only", "webhook")}},
		"plain":         {},
	}, map[string]string{"pager-backend": "pager"})
	s := eventsService{a: a}

	list, err := s.ListEvents(t.Context(), "")
	require.NoError(t, err)
	var names []string
	for _, et := range list.Events {
		names = append(names, et.Name)
		require.NotContains(t, et.Delivery, api.MCPEventDeliveryWebhook)
	}
	require.Equal(t, []string{"muster.run.ended", "x_mail_email.received", "x_pager_incident.created"}, names)
	require.Equal(t, []string{"push"}, list.Events[2].Delivery)

	_, err = s.ListEvents(t.Context(), "page-2")
	e, ok := api.AsMCPEventError(err)
	require.True(t, ok)
	require.Equal(t, mcp.INVALID_PARAMS, e.Code)
}

func TestOrganizationPrincipalSeesTheEventsOfItsGrantedServers(t *testing.T) {
	a := eventsAggregator(t, map[string]*eventsBackend{
		"org/mail":  {types: []api.MCPEventType{eventType("email.received", "poll")}},
		"org/pager": {types: []api.MCPEventType{eventType("incident.created", "poll")}},
		"mail":      {types: []api.MCPEventType{eventType("email.received", "poll")}},
	}, nil)
	s := eventsService{a: a}
	p := api.OrganizationPrincipal{ClientID: "client", Namespace: "org", MusterNamespace: "muster", Toolset: []string{"server:mail"}}
	ctx := api.WithOrganizationPrincipal(t.Context(), p)

	list, err := s.ListEvents(ctx, "")
	require.NoError(t, err)
	require.Len(t, list.Events, 1)
	require.Equal(t, "x_org_mail_email.received", list.Events[0].Name)

	_, err = s.PollEvents(ctx, api.MCPEventPollRequest{Name: "x_org_pager_incident.created"})
	e, _ := api.AsMCPEventError(err)
	require.Equal(t, api.MCPEventsForbidden, e.Code, "a server it sees without a grant")
	_, err = s.PollEvents(ctx, api.MCPEventPollRequest{Name: "x_mail_email.received"})
	e, _ = api.AsMCPEventError(err)
	require.Equal(t, api.MCPEventsNotFound, e.Code, "a server of another namespace does not exist for it")
	_, err = s.PollEvents(ctx, api.MCPEventPollRequest{Name: "x_org_mail_email.received"})
	require.NoError(t, err)
}

func TestPollEventsRelaysTheBackendsAnswer(t *testing.T) {
	mail := &eventsBackend{types: []api.MCPEventType{eventType("email.received", "poll", "push"), eventType("pushed", "push")}}
	a := eventsAggregator(t, map[string]*eventsBackend{"mail": mail, "plain": {}}, nil)
	s := eventsService{a: a}

	cursor := "c0"
	result, err := s.PollEvents(t.Context(), api.MCPEventPollRequest{Name: "x_mail_email.received", Arguments: map[string]any{"from": "a"}, Cursor: &cursor})
	require.NoError(t, err)
	require.Equal(t, "x_mail_email.received", result.Events[0].Name)
	require.JSONEq(t, `{"n":12345678901234567890}`, string(result.Events[0].Data))
	require.Equal(t, int64(30000), *result.NextPollMs)
	require.Equal(t, map[string]any{"com.example/quota": 3}, result.Meta, "the server's own protocol entries stay behind")
	require.Equal(t, "email.received", mail.polls[0].Name)
	require.Equal(t, map[string]any{"from": "a"}, mail.polls[0].Arguments)
	require.Equal(t, "c0", *mail.polls[0].Cursor)

	for name, code := range map[string]int{
		"x_mail_pushed":       api.MCPEventsUnsupported, // not delivered by poll
		"x_plain_anything":    api.MCPEventsNotFound,    // no extension
		"x_nowhere_anything":  api.MCPEventsNotFound,    // no server
		"x_mail_unknown.type": -1,                       // asked of the server
	} {
		_, err := s.PollEvents(t.Context(), api.MCPEventPollRequest{Name: name})
		if code == -1 {
			require.NoError(t, err)
			continue
		}
		e, ok := api.AsMCPEventError(err)
		require.True(t, ok, name)
		require.Equal(t, code, e.Code, name)
	}

	mail.pollErr = api.NewMCPEventError(api.MCPEventsNotFound, "gone", map[string]any{"kind": "event"})
	_, err = s.PollEvents(t.Context(), api.MCPEventPollRequest{Name: "x_mail_email.received"})
	e, _ := api.AsMCPEventError(err)
	require.Equal(t, api.MCPEventsNotFound, e.Code)
	mail.pollErr = errors.New("connection refused")
	_, err = s.PollEvents(t.Context(), api.MCPEventPollRequest{Name: "x_mail_email.received"})
	e, _ = api.AsMCPEventError(err)
	require.Equal(t, mcp.INTERNAL_ERROR, e.Code)
	require.Contains(t, e.Message, "server mail")
}

func TestEventNamesSeveralServersCouldOwn(t *testing.T) {
	a := eventsAggregator(t, map[string]*eventsBackend{
		"a":   {types: []api.MCPEventType{eventType("b_c", "poll")}},
		"a_b": {types: []api.MCPEventType{eventType("other", "poll")}},
	}, nil)
	candidates := a.registry.EventCandidates("x_a_b_c")
	require.Contains(t, candidates, eventCandidate{server: "a", event: "b_c"})
	require.Contains(t, candidates, eventCandidate{server: "a_b", event: "c"})
	target, err := a.resolveEvent(t.Context(), "x_a_b_c", true)
	require.NoError(t, err)
	require.Equal(t, "a", target.server.Name)
	require.Equal(t, "b_c", target.event)

	_, err = a.resolveEvent(t.Context(), "x_a_b_missing", true)
	require.Error(t, err)

	// A name that already carried the prefix is exposed without repeating
	// it, as a tool's is: the exposed name stands for both.
	require.Equal(t, "x_a_x", a.registry.ExposedEventName("a", "a_x"))
	require.Equal(t, []eventCandidate{{server: "a", event: "x"}, {server: "a", event: "a_x"}}, a.registry.EventCandidates("x_a_x"))
}

func TestDescribeEventKnowsCachedAndOwnEventTypes(t *testing.T) {
	registerSource(t, &sourceStub{})
	a := eventsAggregator(t, map[string]*eventsBackend{"mail": {types: []api.MCPEventType{eventType("email.received", "poll")}}}, nil)
	s := eventsService{a: a}
	et, ok := s.DescribeEvent(t.Context(), "x_mail_email.received")
	require.True(t, ok)
	require.Equal(t, "x_mail_email.received", et.Name)
	_, ok = s.DescribeEvent(t.Context(), "muster.run.ended")
	require.True(t, ok)
	_, ok = s.DescribeEvent(t.Context(), "x_mail_unknown")
	require.False(t, ok)
}

func TestOwnSourcesArePolledAndStreamed(t *testing.T) {
	source := &sourceStub{wake: make(chan struct{}, 1)}
	registerSource(t, source)
	a := eventsAggregator(t, nil, nil)
	s := eventsService{a: a}

	result, err := s.PollEvents(t.Context(), api.MCPEventPollRequest{Name: "muster.run.ended"})
	require.NoError(t, err)
	require.Equal(t, "run-1", result.Events[0].EventID)

	sink := &relaySink{events: make(chan api.MCPEventOccurrence, 1)}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	cursor := "r0"
	go func() {
		done <- s.StreamEvents(ctx, api.MCPEventStreamRequest{Name: "muster.run.ended", Cursor: &cursor}, sink)
	}()
	require.Equal(t, "run-1", (<-sink.events).EventID)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
}

func TestAdvertiseEventsOnStreamableHTTPOnly(t *testing.T) {
	a := bareAggregator()
	var capabilities mcp.ServerCapabilities
	a.advertiseEvents(&capabilities)
	require.Contains(t, capabilities.Extensions, api.MCPEventsExtension)

	a.config.Transport = config.MCPTransportStdio
	capabilities = mcp.ServerCapabilities{}
	a.advertiseEvents(&capabilities)
	require.NotContains(t, capabilities.Extensions, api.MCPEventsExtension)
	require.NotNil(t, a.eventsHandler(nil))
}

func TestRelayedEventErrors(t *testing.T) {
	e, _ := api.AsMCPEventError(relayedEventError("mail", "x_mail_e", &sessionNotAuthenticatedError{server: "mail"}))
	require.Equal(t, api.MCPEventsForbidden, e.Code)
	e, _ = api.AsMCPEventError(relayedEventError("mail", "x_mail_e", internalmcp.ErrEventsUnsupported))
	require.Equal(t, api.MCPEventsNotFound, e.Code)
	e, _ = api.AsMCPEventError(relayedEventError("mail", "x_mail_e", api.NewMCPEventError(mcp.HEADER_MISMATCH, "Mcp-Param-Region", nil)))
	require.Equal(t, mcp.INTERNAL_ERROR, e.Code)
	require.ErrorIs(t, relayedEventError("mail", "x_mail_e", context.Canceled), context.Canceled)
}

func TestEventsOfServersTheCallerDoesNotSeeDoNotExist(t *testing.T) {
	a := eventsAggregator(t, map[string]*eventsBackend{
		"org-a/mail": {types: []api.MCPEventType{eventType("email.received", "poll")}},
		"org-b/mail": {types: []api.MCPEventType{eventType("email.received", "poll")}},
	}, nil)
	useVisibility(t, api.ServersOfNamespacesVisible("muster", []string{"org-a"}))
	s := eventsService{a: a}

	list, err := s.ListEvents(t.Context(), "")
	require.NoError(t, err)
	require.Len(t, list.Events, 1)
	require.Equal(t, "x_org-a_mail_email.received", list.Events[0].Name)

	_, err = s.PollEvents(t.Context(), api.MCPEventPollRequest{Name: "x_org-b_mail_email.received"})
	e, _ := api.AsMCPEventError(err)
	require.Equal(t, api.MCPEventsNotFound, e.Code)
	_, err = s.PollEvents(t.Context(), api.MCPEventPollRequest{Name: "x_org-a_mail_email.received"})
	require.NoError(t, err)
}
