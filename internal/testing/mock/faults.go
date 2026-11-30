package mock

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// Fault is how a mock tool's call is answered in place of the tool's
// response: the ways a real edge fails a caller.
type Fault string

const (
	// FaultTransient fails the call at the transport, HTTP 503 with
	// Retry-After: 1, as a flaky edge or its gateway does.
	FaultTransient Fault = "transient"
	// FaultRefusal answers with a well-formed tool result with isError set:
	// the edge's "no" (not found, forbidden, conflict).
	FaultRefusal Fault = "refusal"
	// FaultBug answers with a JSON-RPC internal error (-32603): the edge
	// broke.
	FaultBug Fault = "bug"
	// FaultHang never answers: the request is held until its caller gives
	// up (the request's context ends) or the fault is cleared, which lets
	// the call through to the tool's response.
	FaultHang Fault = "hang"
)

// transientRetryAfterSeconds is the Retry-After of a FaultTransient answer.
const transientRetryAfterSeconds = 1

// Faults are the faults a scenario can arm, in the order they are documented.
var Faults = []Fault{FaultTransient, FaultRefusal, FaultBug, FaultHang}

// ParseFault returns the Fault named name.
func ParseFault(name string) (Fault, error) {
	for _, f := range Faults {
		if string(f) == name {
			return f, nil
		}
	}
	return "", fmt.Errorf("unknown fault %q: one of %v", name, Faults)
}

// defaultMessage is what a fault answers with when the scenario names no
// message.
func (f Fault) defaultMessage() string {
	switch f {
	case FaultTransient:
		return http.StatusText(http.StatusServiceUnavailable)
	case FaultRefusal:
		return "the backend refused the call"
	default:
		return "internal error"
	}
}

// toolFault is one armed fault: of one tool, or of every tool of a server.
type toolFault struct {
	kind    Fault
	message string
	// remaining is how many more calls the fault answers; below zero, every
	// call until it is cleared. Guarded by the table's mutex.
	remaining int
	// held is how many calls the fault holds right now (FaultHang).
	// Guarded by the table's mutex.
	held int
	// released is closed when the fault is cleared or replaced, which lets
	// the calls it holds through.
	released chan struct{}
}

// faultTable holds a server's armed tool faults. A fault that answered its
// last call stays in the table until cleared, so clearing still releases
// the calls it holds.
type faultTable struct {
	mu sync.Mutex
	// byTool maps a tool name to its fault; "" is the fault of every tool.
	byTool map[string]*toolFault
}

// set arms fault for the next times calls of tool (every tool of the
// server when tool is ""), or for every call until cleared when times is
// zero or less. A fault the tool had is replaced, and the calls it holds
// are let through.
func (t *faultTable) set(tool string, kind Fault, times int, message string) {
	if times <= 0 {
		times = -1
	}
	if message == "" {
		message = kind.defaultMessage()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.byTool == nil {
		t.byTool = make(map[string]*toolFault)
	}
	if old := t.byTool[tool]; old != nil {
		close(old.released)
	}
	t.byTool[tool] = &toolFault{kind: kind, message: message, remaining: times, released: make(chan struct{})}
}

// clear removes the fault of tool, or every fault of the server when tool
// is "", and lets the calls they hold through. It reports how many faults
// it removed and how many held calls it let through.
func (t *faultTable) clear(tool string) (cleared, released int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for name, fault := range t.byTool {
		if tool != "" && name != tool {
			continue
		}
		cleared++
		released += fault.held
		close(fault.released)
		delete(t.byTool, name)
	}
	return cleared, released
}

// take returns the fault that answers a call of tool now, and counts the
// call against it: the tool's own fault first, else the server's; nil when
// neither has calls left to answer.
func (t *faultTable) take(tool string) *toolFault {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, name := range []string{tool, ""} {
		fault := t.byTool[name]
		if fault == nil || fault.remaining == 0 {
			continue
		}
		if fault.remaining > 0 {
			fault.remaining--
		}
		return fault
	}
	return nil
}

// hold holds a call a FaultHang answers until the fault is cleared, true,
// or the caller gives up, false.
func (t *faultTable) hold(ctx context.Context, fault *toolFault) bool {
	t.mu.Lock()
	fault.held++
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		fault.held--
		t.mu.Unlock()
	}()
	select {
	case <-fault.released:
		return true
	case <-ctx.Done():
		return false
	}
}

// toolFaultKey carries the fault that answers a call from the recorder,
// which takes it from the table on receipt, to the tool handler middleware.
type toolFaultKey struct{}

func withToolFault(ctx context.Context, fault *toolFault) context.Context {
	return context.WithValue(ctx, toolFaultKey{}, fault)
}

func toolFaultFrom(ctx context.Context) *toolFault {
	fault, _ := ctx.Value(toolFaultKey{}).(*toolFault)
	return fault
}

// answerToolFaults is the tool handler middleware of every HTTP mock: a
// call the recorder found a FaultRefusal or FaultBug for is answered by it
// instead of the tool. mcp-go answers a handler's error with -32603.
func answerToolFaults(next server.ToolHandlerFunc) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		fault := toolFaultFrom(ctx)
		switch {
		case fault == nil:
		case fault.kind == FaultRefusal:
			return mcp.NewToolResultError(fault.message), nil
		case fault.kind == FaultBug:
			return nil, errors.New(fault.message)
		}
		return next(ctx, request)
	}
}
