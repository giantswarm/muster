package call

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"k8s.io/utils/clock"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/durable/leader"
)

// MetaKey is the _meta entry a keyed call carries its key in.
const MetaKey = api.IdempotencyKeyRequestMetaKey

// Key returns the default idempotency key of a call step: the run, the
// state, the attempt of that state and the step.
func Key(runUID, state string, attempt int, step string) string {
	return strings.Join([]string{runUID, state, strconv.Itoa(attempt), step}, "/")
}

// Class is how a call ended.
type Class string

// The classes of a call's outcome.
const (
	// OK: the tool answered.
	OK Class = "ok"
	// Refusal: the tool answered that it would not do it (isError).
	Refusal Class = "refusal"
	// Transient: the tool could not be reached or was overloaded; the same
	// call may succeed later.
	Transient Class = "transient"
	// Bug: the request is wrong (a JSON-RPC error); repeating it won't help.
	Bug Class = "bug"
)

// refusalError marks a permanent refusal produced before or during a call
// (such as a permanent organization-principal ActAs failure) so Classify
// returns Refusal and Caller does not retry it.
type refusalError struct{ err error }

func (e *refusalError) Error() string { return e.err.Error() }
func (e *refusalError) Unwrap() error { return e.err }

// Refuse wraps err as a permanent refusal.
func Refuse(err error) error {
	if err == nil {
		return nil
	}
	return &refusalError{err: err}
}

// IsRefusal reports whether err is a permanent refusal error: an
// *api.OrganizationPrincipalCallRefusal, a tool whose server the caller may
// not see (api.ErrNotVisible), or an error wrapped with Refuse.
func IsRefusal(err error) bool {
	var principalRefusal *api.OrganizationPrincipalCallRefusal
	var permanentRefusal *refusalError
	return errors.As(err, &principalRefusal) || errors.As(err, &permanentRefusal) || errors.Is(err, api.ErrNotVisible)
}

// Classify returns the class of a call's result and error.
func Classify(res *mcp.CallToolResult, err error) Class {
	switch {
	case err == nil && res != nil && res.IsError:
		return Refusal
	case err == nil:
		return OK
	case IsRefusal(err):
		return Refusal
	case errors.Is(err, mcp.ErrParseError), errors.Is(err, mcp.ErrInvalidRequest),
		errors.Is(err, mcp.ErrMethodNotFound), errors.Is(err, mcp.ErrInvalidParams),
		errors.Is(err, mcp.ErrInternalError), errors.Is(err, mcp.ErrResourceNotFound):
		return Bug
	default:
		// The network, a gateway, a timeout, an interrupted request, a
		// server muster can't reach right now, or an unavailable Dex
		// (api.ErrOrganizationPrincipalUnavailable).
		return Transient
	}
}

// Tool sends one request for a call. ctx carries the key in its caller
// metadata; the implementation relays it to the tool as _meta.
type Tool interface {
	CallTool(ctx context.Context, tool string, args map[string]any) (*mcp.CallToolResult, error)
}

// Request is one keyed call.
type Request struct {
	// Classify may refine a transport outcome before a retry is chosen.
	Classify func(Result) Result
	// Tool is the tool as the definition names it.
	Tool string
	// Args are the evaluated arguments.
	Args map[string]any
	// Key is the call's idempotency key.
	Key string
}

// Result is how a keyed call ended.
type Result struct {
	Class Class
	// Answer is the tool's answer, nil when it gave none.
	Answer *mcp.CallToolResult
	// Err is the last request's error, nil when the tool answered.
	Err error
	// Tries is the number of requests made.
	Tries int
}

// ErrFenced is wrapped by the error Call returns when the fence refused the
// first request: no request was made.
var ErrFenced = errors.New("the call was not made")

// DefaultTries is how many requests Caller makes for a call that keeps
// failing transiently before it gives up for this reconcile.
const DefaultTries = 5

// Caller makes keyed calls through Tool while Fence allows it.
type Caller struct {
	Tool  Tool
	Fence leader.Fence
	// Tries bounds the requests for one call; DefaultTries when zero.
	Tries int
	// Pause returns the wait before try n+1 (n from 1); 100ms doubled each
	// time when nil.
	Pause func(n int) time.Duration
	// Clock times the pauses; the real clock when nil. The pauses don't run
	// on the injected clock: a frozen test clock must not stall a retry.
	Clock clock.Clock
}

func defaultPause(n int) time.Duration {
	return 100 * time.Millisecond << min(n-1, 4)
}

// Call makes req, retrying transient failures with the same key. It returns
// an error only when no request was made (the fence was closed or ctx
// ended); otherwise the Result says how the call ended. A fence that closes
// between retries ends the call with the last transient result.
func (c *Caller) Call(ctx context.Context, req Request) (Result, error) {
	if req.Key == "" {
		return Result{}, errors.New("a keyed call needs a key")
	}
	tries, pause, clk := c.Tries, c.Pause, c.Clock
	if tries <= 0 {
		tries = DefaultTries
	}
	if pause == nil {
		pause = defaultPause
	}
	if clk == nil {
		clk = clock.RealClock{}
	}
	var res Result
	for n := 1; n <= tries; n++ {
		if n > 1 {
			select {
			case <-ctx.Done():
				return res, nil
			case <-clk.After(pause(n - 1)):
			}
		}
		if err := c.Fence.Check(); err != nil {
			if n == 1 {
				return Result{}, fmt.Errorf("%w: %w", ErrFenced, err)
			}
			return res, nil
		}
		if err := ctx.Err(); err != nil {
			if n == 1 {
				return Result{}, fmt.Errorf("%w: %w", ErrFenced, err)
			}
			return res, nil
		}
		res = c.try(ctx, req)
		if req.Classify != nil {
			res = req.Classify(res)
		}
		res.Tries = n
		if res.Class != Transient {
			return res, nil
		}
	}
	return res, nil
}

// try sends one request, with the key added to ctx's caller metadata.
func (c *Caller) try(ctx context.Context, req Request) Result {
	entries := maps.Clone(api.CallerMeta(ctx))
	if entries == nil {
		entries = map[string]any{}
	}
	entries[MetaKey] = req.Key
	keyed, err := api.WithCallerMeta(ctx, entries)
	if err != nil {
		return Result{Class: Bug, Err: err}
	}
	answer, err := c.Tool.CallTool(keyed, req.Tool, req.Args)
	return Result{Class: Classify(answer, err), Answer: answer, Err: err}
}
