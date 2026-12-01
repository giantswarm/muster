package mcpevents

import (
	"context"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/clock"
)

// PollFunc answers one events/poll. For its events to be pushed, it sets
// each occurrence's Cursor to the position after it; the last one defaults
// to the result's cursor.
type PollFunc func(context.Context, api.MCPEventPollRequest) (*api.MCPEventPollResult, error)

// PollStreamOptions tune PollStream.
type PollStreamOptions struct {
	// Clock times the polls; nil is the process clock.
	Clock clock.Clock
	// Heartbeat bounds the interval granted on the stream.
	Heartbeat HeartbeatBounds
	// PollInterval is the wait between polls when a result recommends none
	// and nothing wakes the stream; zero is 5s.
	PollInterval time.Duration
	// MinPollInterval floors a recommended wait; zero is 1s, the floor the
	// extension recommends against a tight loop.
	MinPollInterval time.Duration
}

const (
	defaultPollInterval    = 5 * time.Second
	defaultMinPollInterval = time.Second
	// trackPollStream is the kind of work a stream's polling is tracked as.
	trackPollStream = "events poll stream"
)

// PollStream serves an events/stream of an event type that is read by
// polling (the extension's poll-driven push): the first poll answers the
// subscription (a refusal is the request's error answer), then each poll's
// events are pushed. It polls again at once while a result has more, else
// when wake receives or the recommended interval passed. A poll that fails
// with NotFound, Forbidden, InvalidParams or Unsupported ends the stream
// (notifications/events/terminated); any other failure is reported with
// notifications/events/error and retried. A gap restarts the subscription
// with a fresh notifications/events/active. It returns when ctx ends.
//
// Between waits the stream's polling is work in flight on the process clock
// (clock.Track): a scenario that waits for idle knows the stream is waiting
// for its next poll, and an advance of the clock fires it.
func PollStream(ctx context.Context, req api.MCPEventStreamRequest, poll PollFunc, wake <-chan struct{}, sink api.MCPEventStreamSink, opts PollStreamOptions) error {
	clk := opts.Clock
	if clk == nil {
		clk = clock.Process()
	}
	busy := clock.Track(trackPollStream)
	defer func() { busy() }()
	next := api.MCPEventPollRequest{Name: req.Name, Arguments: req.Arguments, Cursor: req.Cursor, MaxAgeMs: req.MaxAgeMs}
	res, err := poll(ctx, next)
	if err != nil {
		return err
	}
	heartbeatMs := opts.Heartbeat.Grant(req.HeartbeatMs).Milliseconds()
	if err := sink.Active(api.MCPEventStreamActive{Cursor: activeCursor(next.Cursor, res), Truncated: res.Truncated, HeartbeatMs: heartbeatMs}); err != nil {
		return err
	}
	// maxAgeMs bounds the replay the subscription starts with only.
	next.MaxAgeMs = nil
	for {
		if err := deliver(sink, res); err != nil {
			return err
		}
		next.Cursor = res.Cursor
		if !res.HasMore {
			busy()
			if err := waitForPoll(ctx, clk, pollWait(res, opts), wake); err != nil {
				return err
			}
			busy = clock.Track(trackPollStream)
		}
		res, err = poll(ctx, next)
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case err != nil:
			e := errorOf(err)
			if terminal(e.Code) {
				return e
			}
			if err := sink.Error(*e); err != nil {
				return err
			}
			res = &api.MCPEventPollResult{Cursor: next.Cursor}
		case res.Truncated:
			if err := sink.Active(api.MCPEventStreamActive{Cursor: activeCursor(next.Cursor, res), Truncated: true, HeartbeatMs: heartbeatMs}); err != nil {
				return err
			}
		case len(res.Events) == 0 && !sameCursor(res.Cursor, next.Cursor):
			if err := sink.Heartbeat(res.Cursor); err != nil {
				return err
			}
		}
	}
}

// activeCursor is the position a subscription (re)starts from: where the
// poll left off when it found nothing, else where it was asked to start
// (each event then carries its own).
func activeCursor(asked *string, res *api.MCPEventPollResult) *string {
	if len(res.Events) == 0 || asked == nil {
		return res.Cursor
	}
	return asked
}

// deliver pushes a poll result's events, each with the cursor after it.
func deliver(sink api.MCPEventStreamSink, res *api.MCPEventPollResult) error {
	for i, o := range res.Events {
		if o.Cursor == nil && i == len(res.Events)-1 {
			o.Cursor = res.Cursor
		}
		if err := sink.Event(o); err != nil {
			return err
		}
	}
	return nil
}

// pollWait is how long to wait before the next poll: the result's
// recommendation, floored, or the default interval.
func pollWait(res *api.MCPEventPollResult, opts PollStreamOptions) time.Duration {
	floor := opts.MinPollInterval
	if floor <= 0 {
		floor = defaultMinPollInterval
	}
	if res.NextPollMs != nil {
		return max(time.Duration(*res.NextPollMs)*time.Millisecond, floor)
	}
	if opts.PollInterval > 0 {
		return max(opts.PollInterval, floor)
	}
	return defaultPollInterval
}

// waitForPoll waits for d to pass or wake to receive.
func waitForPoll(ctx context.Context, clk clock.Clock, d time.Duration, wake <-chan struct{}) error {
	timer := clk.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-wake:
	case <-timer.C():
	}
	return nil
}

// terminal reports whether a poll failure ends a subscription: the
// subscription is invalid, not a single fetch.
func terminal(code int) bool {
	switch code {
	case api.MCPEventsNotFound, api.MCPEventsForbidden, api.MCPEventsUnsupported, mcp.INVALID_PARAMS:
		return true
	}
	return false
}

func sameCursor(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
