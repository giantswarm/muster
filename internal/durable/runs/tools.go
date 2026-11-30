package runs

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/durable/call"
)

// Tools resolves and calls the downstream tools runs use.
type Tools interface {
	// Resolve returns the tool of server in namespace as muster exposes it,
	// with its annotations (readOnlyHint, destructiveHint, idempotentHint),
	// and whether muster serves it: a definition names the servers of its
	// run's own namespace only. A server that serves the namespace's
	// organization principal is resolved as the principal lists it, which
	// may connect the principal to the server within ctx.
	Resolve(ctx context.Context, namespace, server, tool string) (api.ServerTool, bool)
	// CallTool calls an exposed tool through the aggregator. ctx carries a
	// call's idempotency key in its caller metadata (call.Caller adds it),
	// and the organization principal when ActAs returned it.
	CallTool(ctx context.Context, exposed string, args map[string]any) (*mcp.CallToolResult, error)
	// Principal returns the subject calls in namespace are made as,
	// recorded on history rows ("client:<id>" when namespace has an
	// organization principal, "" for muster itself), and whether namespace
	// has an organization principal configured.
	Principal(namespace string) (subject string, ok bool)
	// ActAs returns ctx acting as namespace's organization principal, and
	// that principal. It fails when namespace has no configured principal,
	// its client Secret cannot be read, or Dex refuses or does not answer
	// (wrapping api.ErrOrganizationPrincipalUnavailable when Dex does not
	// answer); ctx is then returned as it was, with namespace's configured
	// principal when it has one.
	ActAs(ctx context.Context, namespace string) (context.Context, api.OrganizationPrincipal, error)
}

// MetaNextPollMs is the _meta entry of an observation's answer that says,
// in milliseconds, when to poll it next.
const MetaNextPollMs = "nextPollMs"

// The poll interval without _meta.nextPollMs, and the shortest one muster
// honours.
const (
	DefaultPollInterval      = time.Minute
	defaultEventPollInterval = 15 * time.Second
	MinPollInterval          = time.Second
)

// trackedTools is call.Tool over Tools, telling Track about each request and,
// when asPrincipal is true, obtaining the namespace's organization principal
// context before calling the tool.
type trackedTools struct {
	c           *Controller
	namespace   string
	asPrincipal bool
	principal   string
}

func (t *trackedTools) CallTool(ctx context.Context, exposed string, args map[string]any) (*mcp.CallToolResult, error) {
	defer t.c.cfg.Track(TrackRun)()
	if t.asPrincipal {
		var (
			p   api.OrganizationPrincipal
			err error
		)
		ctx, p, err = t.c.cfg.Tools.ActAs(ctx, t.namespace)
		if err != nil {
			if errors.Is(err, api.ErrOrganizationPrincipalUnavailable) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			return nil, call.Refuse(err)
		}
		t.principal = p.Subject()
	}
	return t.c.cfg.Tools.CallTool(ctx, exposed, args)
}

var _ call.Tool = (*trackedTools)(nil)

// splitTool splits a definition's <MCPServer>.<tool>.
func splitTool(ref string) (server, tool string) {
	server, tool, _ = strings.Cut(ref, ".")
	return server, tool
}

// answerOf is a tool's answer as an object: its structured content, else
// its text parsed as a JSON object, else {"text": <text>}; nil when it gave
// none.
func answerOf(res *mcp.CallToolResult) map[string]any {
	if res == nil {
		return nil
	}
	if res.StructuredContent != nil {
		if m, ok := asObject(res.StructuredContent); ok {
			return m
		}
	}
	text := textOf(res)
	if text == "" {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(text), &m); err == nil && m != nil {
		return m
	}
	return map[string]any{"text": text}
}

// asObject round-trips v through JSON, so an answer reads the same whether
// it came over the wire or from an in-process tool.
func asObject(v any) (map[string]any, bool) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, false
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil, false
	}
	return m, true
}

// textOf joins the text contents of a result.
func textOf(res *mcp.CallToolResult) string {
	var parts []string
	for _, c := range res.Content {
		switch t := c.(type) {
		case mcp.TextContent:
			parts = append(parts, t.Text)
		case *mcp.TextContent:
			parts = append(parts, t.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// messageOf is what a call's outcome says in words: the refusal's text or
// the error.
func messageOf(r call.Result) string {
	if r.Err != nil {
		return r.Err.Error()
	}
	if r.Answer != nil && r.Answer.IsError {
		return textOf(r.Answer)
	}
	return ""
}

// pollInterval is when an observation's answer asks to be polled next.
func pollInterval(res *mcp.CallToolResult) time.Duration {
	if res == nil || res.Meta == nil {
		return DefaultPollInterval
	}
	return hintedInterval(res.Meta.AdditionalFields[MetaNextPollMs], DefaultPollInterval)
}

func hintedInterval(hint any, fallback time.Duration) time.Duration {
	ms, ok := number(hint)
	if !ok || ms <= 0 {
		return fallback
	}
	if ms > float64(math.MaxInt64/int64(time.Millisecond)) {
		return time.Duration(math.MaxInt64)
	}
	return max(time.Duration(ms*float64(time.Millisecond)), MinPollInterval)
}

func number(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case int32:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}
