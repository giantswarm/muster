package api

import (
	"context"
	"sync"
)

// ToolsetGate checks a tool call against the toolsets that bound its request
// (the toolset bound to the session and the request's X-Muster-Toolset
// header), the check call_tool makes. The aggregator asks it for the calls it
// dispatches for an organization principal that did not come through
// call_tool, such as a workflow's steps: the principal's toolset bounds every
// call made as the principal, not only the ones it names itself.
type ToolsetGate interface {
	// RefuseOutsideToolset returns the refusal of a call to name with args
	// that falls outside a toolset bounding ctx's request, and nil for a call
	// inside them or a request no toolset bounds.
	RefuseOutsideToolset(ctx context.Context, name string, args map[string]any) error
}

var (
	toolsetGateMu sync.RWMutex
	toolsetGate   ToolsetGate
)

// RegisterToolsetGate registers the toolset gate; nil removes it.
func RegisterToolsetGate(g ToolsetGate) {
	toolsetGateMu.Lock()
	defer toolsetGateMu.Unlock()
	toolsetGate = g
}

// GetToolsetGate returns the registered toolset gate, or nil.
func GetToolsetGate() ToolsetGate {
	toolsetGateMu.RLock()
	defer toolsetGateMu.RUnlock()
	return toolsetGate
}
