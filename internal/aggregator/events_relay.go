package aggregator

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/clock"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// An events/stream of a server's event type is relayed per caller: muster
// opens the server's stream as the caller, on the connection its events
// requests go out on (eventClient), and hands what it delivers to the
// caller's stream under the caller's request ID and the exposed name. When
// the caller's stream ends, the server's ends with it. When the server's
// stream breaks off -- a dropped connection, a dead stream, a server that
// closed it -- muster opens it again from the last cursor it relayed, while
// the caller's stream stays open and its heartbeats go on; a gap the server
// reports on the reopened stream reaches the caller as a fresh
// notifications/events/active. A refusal of the server (the event type gone
// or changed, access revoked) and the end of the session's access to the
// server end the caller's stream with notifications/events/terminated.

// eventRelayRetry bounds the wait before a broken server stream is opened
// again, jitter left aside; eventRelayRecheck is how often a relayed stream
// checks the caller still sees the server (a RoleBinding gone, a toolset
// that no longer admits it).
var (
	eventRelayRetryMin = time.Second
	eventRelayRetryMax = 30 * time.Second
	eventRelayRecheck  = 5 * time.Minute
)

// relayEventStream relays the server's stream of target to sink until ctx
// ends or the stream is over for good.
func (a *AggregatorServer) relayEventStream(ctx context.Context, target *eventTarget, req api.MCPEventStreamRequest, sink api.MCPEventStreamSink) error {
	info := target.server
	relay := &eventRelay{sink: sink, exposed: req.Name}
	streamCtx, revoke := context.WithCancel(ctx)
	defer revoke()
	if info.RequiresSessionAuth() {
		// A sign-out or a lost credential evicts the session's connection;
		// the relay then checks the session's access again (resourceRelays).
		sessionID, sub := getSessionIDFromContext(ctx), getUserSubjectFromContext(ctx)
		authorized := func() bool { return a.relayAuthorized(ctx, info, sessionID, sub) }
		defer a.relayRegistry().add(sessionID, info.Name, authorized, revoke)()
	}
	go recheckEventAccess(streamCtx, info, revoke, eventRelayRecheck)

	// ended is how the caller's stream ends once streamCtx did: the
	// caller left, or the session lost its access to the server.
	ended := func() error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return api.NewMCPEventError(api.MCPEventsForbidden, "the session no longer reaches server "+info.Name, nil)
	}
	backend := req
	backend.Name = target.event
	wait := eventRelayRetryMin
	for {
		confirmed := relay.confirmations()
		err := a.streamOnce(streamCtx, info, backend, relay)
		switch {
		case streamCtx.Err() != nil:
			return ended()
		case !relay.isStarted():
			return relayedEventError(info.Name, req.Name, err)
		}
		if e, ok := api.AsMCPEventError(relayedEventError(info.Name, req.Name, err)); ok && e.Code != mcp.INTERNAL_ERROR {
			return e
		}
		if relay.confirmations() > confirmed {
			// The stream was up: a new break starts the backoff over.
			wait = eventRelayRetryMin
		}
		logging.InfoWithAttrs("Aggregator", "Relayed event stream broke off, reopening",
			slog.String("server", info.Name),
			slog.String("event", req.Name),
			slog.Any("error", err),
			slog.Duration("after", wait))
		// Jitter keeps the streams a server restart broke from all
		// returning at once.
		timer := clock.Process().NewTimer(wait + rand.N(wait/2+1)) //nolint:gosec // G404: spreads reconnects, guards nothing
		select {
		case <-streamCtx.Done():
			timer.Stop()
			return ended()
		case <-timer.C():
		}
		if refusal := eventAccessOf(ctx).refusal(info); refusal != nil {
			return api.NewMCPEventError(api.MCPEventsForbidden, "server "+info.Name+" is no longer available to the caller", nil)
		}
		wait = min(2*wait, eventRelayRetryMax)
		backend.Cursor = relay.lastCursor()
		backend.MaxAgeMs = nil
	}
}

// recheckEventAccess ends a relayed stream (revoke) once the caller of ctx
// no longer sees the server, checked every interval.
func recheckEventAccess(ctx context.Context, info *ServerInfo, revoke context.CancelFunc, interval time.Duration) {
	ticker := clock.Process().NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C():
			if eventAccessOf(ctx).refusal(info) != nil {
				revoke()
				return
			}
		}
	}
}

// streamOnce opens the server's stream once and relays it until it ends.
func (a *AggregatorServer) streamOnce(ctx context.Context, info *ServerInfo, req api.MCPEventStreamRequest, relay *eventRelay) error {
	ec, err := a.eventClient(ctx, info)
	if err != nil {
		return err
	}
	err = ec.StreamEvents(ctx, req, relay)
	if err == nil {
		// The server closed the stream without ending the subscription.
		err = errors.New("the server closed the stream")
	}
	return err
}

// eventRelay is the sink of the server's streams of one relayed
// subscription: it renames the events, keeps the last cursor, and turns the
// confirmation of a reopened stream into what the caller needs to know.
type eventRelay struct {
	sink    api.MCPEventStreamSink
	exposed string

	mu        sync.Mutex
	started   bool
	confirmed int
	heartbeat int64
	cursor    *string
}

// confirmations counts the server's confirmations of its streams so far.
func (r *eventRelay) confirmations() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.confirmed
}

func (r *eventRelay) isStarted() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.started
}

func (r *eventRelay) lastCursor() *string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cursor
}

// Active confirms the subscription to the caller the first time. A reopened
// stream's confirmation is passed on only when it reports a gap or another
// heartbeat interval; otherwise it advances the caller's cursor like a
// heartbeat.
func (r *eventRelay) Active(active api.MCPEventStreamActive) error {
	r.mu.Lock()
	first := !r.started
	changed := active.HeartbeatMs != r.heartbeat
	r.started, r.heartbeat, r.cursor = true, active.HeartbeatMs, active.Cursor
	r.confirmed++
	r.mu.Unlock()
	if first || active.Truncated || changed {
		return r.sink.Active(active)
	}
	return r.sink.Heartbeat(active.Cursor)
}

// Event passes an occurrence on under the exposed name.
func (r *eventRelay) Event(o api.MCPEventOccurrence) error {
	r.mu.Lock()
	r.cursor = o.Cursor
	r.mu.Unlock()
	o.Name = r.exposed
	return r.sink.Event(o)
}

// Heartbeat passes the server's cursor on.
func (r *eventRelay) Heartbeat(cursor *string) error {
	r.mu.Lock()
	r.cursor = cursor
	r.mu.Unlock()
	return r.sink.Heartbeat(cursor)
}

// Error passes a recoverable failure on.
func (r *eventRelay) Error(e api.MCPEventError) error {
	return r.sink.Error(e)
}
