package mcpevents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/clock"
)

// errBeforeActive refuses an occurrence or heartbeat a service hands the
// sink before it confirmed the subscription.
var errBeforeActive = errors.New("the stream delivered before notifications/events/active")

// serveStream answers an events/stream: a JSON error answer when the service
// refuses it before confirming the subscription, an SSE response otherwise.
// The response ends with notifications/events/terminated when the service
// fails after confirming, and with the final result whenever the server
// closes the stream; a client that went away gets neither.
func (h *handler) serveStream(ctx context.Context, w http.ResponseWriter, id json.RawMessage, req api.MCPEventStreamRequest) {
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	sink := &sseSink{
		w:      w,
		rc:     http.NewResponseController(w),
		id:     id,
		clock:  h.opts.Clock,
		bounds: h.opts.Heartbeat,
		cancel: cancel,
	}
	err := h.svc.StreamEvents(streamCtx, req, sink)
	sink.finish(ctx, err)
}

// sseSink writes a stream's notifications as SSE frames of the request's
// response, each tagged with the request's ID as its subscription ID, and
// sends a heartbeat with the last cursor whenever the granted interval
// passes without a message: whatever feeds it, the client sees a live
// stream.
type sseSink struct {
	mu     sync.Mutex
	w      http.ResponseWriter
	rc     *http.ResponseController
	id     json.RawMessage
	clock  clock.Clock
	bounds HeartbeatBounds
	// cancel ends the service's stream when a write fails.
	cancel context.CancelFunc

	started   bool
	broken    error
	cursor    *string
	interval  time.Duration
	lastWrite time.Time
	stopBeat  chan struct{}
	beatDone  chan struct{}
}

// Active confirms the subscription with the interval this server grants
// (the source's grant within the server's bounds), or restarts it after a
// gap.
func (s *sseSink) Active(a api.MCPEventStreamActive) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.broken != nil {
		return s.broken
	}
	suggested := a.HeartbeatMs
	s.interval = s.bounds.Grant(&suggested)
	a.HeartbeatMs = s.interval.Milliseconds()
	if !s.started {
		s.w.Header().Set("Content-Type", "text/event-stream")
		s.w.Header().Set("Cache-Control", "no-cache")
		s.w.WriteHeader(http.StatusOK)
		s.started = true
		s.stopBeat = make(chan struct{})
		s.beatDone = make(chan struct{})
		go s.beat()
	}
	s.cursor = a.Cursor
	return s.write(NotificationActive, a)
}

// Event delivers an occurrence.
func (s *sseSink) Event(o api.MCPEventOccurrence) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writable(); err != nil {
		return err
	}
	s.cursor = o.Cursor
	return s.write(NotificationEvent, o)
}

// Heartbeat advances the cursor.
func (s *sseSink) Heartbeat(cursor *string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writable(); err != nil {
		return err
	}
	s.cursor = cursor
	return s.write(NotificationHeartbeat, heartbeat{Cursor: cursor})
}

// Error reports a recoverable failure.
func (s *sseSink) Error(e api.MCPEventError) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.writable(); err != nil {
		return err
	}
	return s.write(NotificationError, streamError{Error: e})
}

type heartbeat struct {
	Cursor *string `json:"cursor"`
}

type streamError struct {
	Error api.MCPEventError `json:"error"`
}

// writable reports why nothing may be written yet, or any more. Caller
// holds mu.
func (s *sseSink) writable() error {
	if s.broken != nil {
		return s.broken
	}
	if !s.started {
		return errBeforeActive
	}
	return nil
}

// write sends one notification. A failed write means the client is gone:
// the sink breaks and ends the service's stream. Caller holds mu.
func (s *sseSink) write(method string, params any) error {
	raw, err := tagged(params, s.id)
	if err == nil {
		message := map[string]any{"jsonrpc": mcp.JSONRPC_VERSION, "method": method, "params": raw}
		err = s.frame(message)
	}
	if err != nil {
		s.broken = err
		s.cancel()
		return err
	}
	s.lastWrite = s.clock.Now()
	return nil
}

// frame writes one SSE frame and flushes it. Caller holds mu.
func (s *sseSink) frame(message any) error {
	raw, err := json.Marshal(message)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(s.w, "event: message\ndata: %s\n\n", raw); err != nil {
		return err
	}
	return s.rc.Flush()
}

// tagged returns params with the stream's subscription ID in their _meta.
func tagged(params any, id json.RawMessage) (json.RawMessage, error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	if fields == nil {
		fields = map[string]json.RawMessage{}
	}
	meta := map[string]json.RawMessage{}
	if existing, ok := fields["_meta"]; ok {
		_ = json.Unmarshal(existing, &meta)
	}
	meta[mcp.MetaKeySubscriptionID] = id
	if fields["_meta"], err = json.Marshal(meta); err != nil {
		return nil, err
	}
	return json.Marshal(fields)
}

// beat sends a heartbeat each time the granted interval passes without a
// message, until the stream finishes.
func (s *sseSink) beat() {
	defer close(s.beatDone)
	s.mu.Lock()
	timer := s.clock.NewTimer(s.interval)
	s.mu.Unlock()
	defer timer.Stop()
	for {
		select {
		case <-s.stopBeat:
			return
		case <-timer.C():
			s.mu.Lock()
			wait := s.interval - s.clock.Since(s.lastWrite)
			if wait <= 0 {
				if s.broken != nil || s.write(NotificationHeartbeat, heartbeat{Cursor: s.cursor}) != nil {
					s.mu.Unlock()
					return
				}
				wait = s.interval
			}
			s.mu.Unlock()
			timer.Reset(wait)
		}
	}
}

// finish ends the response once the service returned err.
func (s *sseSink) finish(ctx context.Context, err error) {
	s.mu.Lock()
	started := s.started
	s.mu.Unlock()
	if started {
		close(s.stopBeat)
		<-s.beatDone
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil || s.broken != nil {
		// The client went away: there is no one to answer.
		return
	}
	if !started {
		if err == nil {
			err = errors.New("the stream ended before it was confirmed")
		}
		writeError(s.w, s.id, err)
		return
	}
	if err != nil {
		if s.write(NotificationTerminated, streamError{Error: *errorOf(err)}) != nil {
			return
		}
	}
	result, rerr := completeResult(nil, map[string]any{mcp.MetaKeySubscriptionID: s.id})
	if rerr != nil {
		return
	}
	_ = s.frame(map[string]any{"jsonrpc": mcp.JSONRPC_VERSION, "id": s.id, "result": result})
}
