package mcpevents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/clock"
)

// The ways an events/stream ends that are neither the server's answer nor
// the caller's cancellation.
var (
	// ErrStreamDead is a stream that sent nothing for three times its
	// granted heartbeat interval: the client reconnects with its cursor.
	ErrStreamDead = errors.New("the event stream sent nothing for three heartbeat intervals")
	// ErrStreamOverrun is a stream whose notifications arrived faster than
	// its sink took them.
	ErrStreamOverrun = errors.New("the event stream's reader fell behind")
	// ErrNotActivated is a stream that did not confirm the subscription in
	// time.
	ErrNotActivated = errors.New("the event stream was not confirmed in time")
)

// inboxSize is how many notifications a stream holds for its sink.
const inboxSize = 256

// Router hands the notifications/events/* of a connection to the stream
// they belong to, by the subscription ID in their _meta: the ID of the
// events/stream request. A connection carries one Router; its notification
// handler offers every notification to Route.
type Router struct {
	mu      sync.Mutex
	streams map[string]*inbox
}

type inbox struct {
	notifications chan mcp.JSONRPCNotification
	overrun       chan struct{}
	once          sync.Once
}

// Route takes the notification when it belongs to a stream of the
// connection, and reports whether it did. It never blocks.
func (r *Router) Route(n mcp.JSONRPCNotification) bool {
	switch n.Method {
	case NotificationActive, NotificationEvent, NotificationHeartbeat, NotificationError, NotificationTerminated:
	default:
		return false
	}
	id, ok := subscriptionID(n.Params.Meta)
	if !ok {
		return false
	}
	r.mu.Lock()
	in := r.streams[id]
	r.mu.Unlock()
	if in == nil {
		// A stream that already ended: nothing else may have it.
		return true
	}
	select {
	case in.notifications <- n:
	default:
		in.once.Do(func() { close(in.overrun) })
	}
	return true
}

func (r *Router) open(id string) *inbox {
	in := &inbox{notifications: make(chan mcp.JSONRPCNotification, inboxSize), overrun: make(chan struct{})}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.streams == nil {
		r.streams = map[string]*inbox{}
	}
	r.streams[id] = in
	return in
}

func (r *Router) close(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.streams, id)
}

// subscriptionID reads io.modelcontextprotocol/subscriptionId as the key the
// Router files streams under.
func subscriptionID(meta map[string]any) (string, bool) {
	switch id := meta[mcp.MetaKeySubscriptionID].(type) {
	case string:
		return id, true
	case nil:
		return "", false
	default:
		raw, err := json.Marshal(id)
		return string(raw), err == nil
	}
}

// StreamOptions tune Stream.
type StreamOptions struct {
	// Clock runs the heartbeat watchdog; nil is the process clock.
	Clock clock.Clock
	// ActivationTimeout bounds the wait for notifications/events/active;
	// zero waits as long as ctx.
	ActivationTimeout time.Duration
}

// Stream opens an events/stream on the connection and hands what it delivers
// to sink until it ends: nil when the server closed it with its final
// result, the *api.MCPEventError of an error answer or of
// notifications/events/terminated, ErrStreamDead when the server went quiet
// for three heartbeat intervals, ctx's error when ctx ended (the request is
// aborted, and on a transport other than Streamable HTTP cancelled with
// notifications/cancelled), or what the transport or the sink failed with.
// router must be the one the connection's notification handler feeds.
func Stream(ctx context.Context, c Conn, router *Router, req api.MCPEventStreamRequest, eventType *api.MCPEventType, sink api.MCPEventStreamSink, opts StreamOptions) error {
	params := map[string]any{"name": req.Name, "arguments": arguments(req.Arguments), "cursor": cursorParam(req.Cursor)}
	if req.MaxAgeMs != nil {
		params["maxAgeMs"] = *req.MaxAgeMs
	}
	if req.HeartbeatMs != nil {
		params["heartbeatMs"] = *req.HeartbeatMs
	}
	request, err := c.request(MethodStream, params, eventType)
	if err != nil {
		return err
	}
	id, _ := request.ID.Value().(string)
	in := router.open(id)
	defer router.close(id)

	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan streamAnswer, 1)
	go func() {
		res, err := c.Transport.SendRequest(streamCtx, request)
		if err == nil && res != nil {
			done <- streamAnswer{result: res.Error}
			return
		}
		done <- streamAnswer{err: err}
	}()

	s := &clientStream{sink: sink, clock: opts.Clock, in: in}
	if s.clock == nil {
		s.clock = clock.Process()
	}
	if opts.ActivationTimeout > 0 {
		s.arm(opts.ActivationTimeout)
	}
	defer s.disarm()
	answered, err := s.read(ctx, done)
	if !answered && !c.StreamableHTTP {
		// No request to abort: the server learns of the end from
		// notifications/cancelled.
		cancelRequest(c, request.ID)
	}
	return err
}

// streamAnswer is how the events/stream request itself ended.
type streamAnswer struct {
	err    error
	result *mcp.JSONRPCErrorDetails
}

// read delivers the stream's notifications until it ends, and reports
// whether the server answered the request.
func (s *clientStream) read(ctx context.Context, done <-chan streamAnswer) (answered bool, err error) {
	for {
		select {
		case n := <-s.in.notifications:
			if err := s.handle(n); err != nil {
				return false, err
			}
		case <-s.in.overrun:
			return false, ErrStreamOverrun
		case a := <-done:
			// The notifications sent before the answer are queued already:
			// they are delivered first.
			if err := s.drain(); err != nil {
				return true, err
			}
			switch {
			case ctx.Err() != nil:
				return true, ctx.Err()
			case a.err != nil:
				return true, a.err
			case a.result != nil:
				return true, remoteError(a.result)
			default:
				return true, nil
			}
		case <-s.expired():
			if !s.active {
				return false, ErrNotActivated
			}
			return false, ErrStreamDead
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
}

// drain delivers the notifications already queued.
func (s *clientStream) drain() error {
	for {
		select {
		case n := <-s.in.notifications:
			if err := s.handle(n); err != nil {
				return err
			}
		default:
			return nil
		}
	}
}

// cancelRequest tells a server on a transport without a request to abort
// (stdio) that the stream ended: notifications/cancelled, best effort.
func cancelRequest(c Conn, id mcp.RequestId) {
	ctx, cancel := context.WithTimeout(context.Background(), cancelTimeout)
	defer cancel()
	_ = c.Transport.SendNotification(ctx, mcp.JSONRPCNotification{
		JSONRPC: mcp.JSONRPC_VERSION,
		Notification: mcp.Notification{
			Method: string(mcp.MethodNotificationCancelled),
			Params: mcp.NotificationParams{AdditionalFields: map[string]any{
				"requestId": id,
				"reason":    "the subscription ended",
			}},
		},
	})
}

// cancelTimeout bounds the notifications/cancelled of an ended stream.
const cancelTimeout = 5 * time.Second

// clientStream is the state of one stream Stream reads: whether it is
// active, its granted heartbeat interval and the watchdog timer.
type clientStream struct {
	in        *inbox
	sink      api.MCPEventStreamSink
	clock     clock.Clock
	timer     clock.Timer
	active    bool
	heartbeat time.Duration
}

// arm (re)starts the watchdog.
func (s *clientStream) arm(d time.Duration) {
	if s.timer == nil {
		s.timer = s.clock.NewTimer(d)
		return
	}
	s.timer.Stop()
	s.timer.Reset(d)
}

func (s *clientStream) disarm() {
	if s.timer != nil {
		s.timer.Stop()
	}
}

// expired is the watchdog's channel; nil, never ready, while unarmed.
func (s *clientStream) expired() <-chan time.Time {
	if s.timer == nil {
		return nil
	}
	return s.timer.C()
}

// handle passes one notification of the stream to the sink. Every message
// restarts the watchdog once the stream is active: three granted heartbeat
// intervals without one mean the server or the path to it is gone.
func (s *clientStream) handle(n mcp.JSONRPCNotification) error {
	var err error
	switch n.Method {
	case NotificationActive:
		var a api.MCPEventStreamActive
		if err := decodeParams(n, &a); err != nil {
			return err
		}
		s.active = true
		s.heartbeat = time.Duration(a.HeartbeatMs) * time.Millisecond
		err = s.sink.Active(a)
	case NotificationEvent:
		var o api.MCPEventOccurrence
		if err := decodeParams(n, &o); err != nil {
			return err
		}
		delete(o.Meta, mcp.MetaKeySubscriptionID)
		if len(o.Meta) == 0 {
			o.Meta = nil
		}
		err = s.sink.Event(o)
	case NotificationHeartbeat:
		var h struct {
			Cursor *string `json:"cursor"`
		}
		if err := decodeParams(n, &h); err != nil {
			return err
		}
		err = s.sink.Heartbeat(h.Cursor)
	case NotificationError, NotificationTerminated:
		var e struct {
			Error api.MCPEventError `json:"error"`
		}
		if err := decodeParams(n, &e); err != nil {
			return err
		}
		if n.Method == NotificationTerminated {
			return &e.Error
		}
		err = s.sink.Error(e.Error)
	}
	if err != nil {
		return err
	}
	if s.active && s.heartbeat > 0 {
		s.arm(3 * s.heartbeat)
	}
	return nil
}

// decodeParams reads a notification's params into v.
func decodeParams(n mcp.JSONRPCNotification, v any) error {
	raw, err := json.Marshal(n.Params)
	if err != nil {
		return fmt.Errorf("encode %s params: %w", n.Method, err)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("decode %s params: %w", n.Method, err)
	}
	return nil
}
