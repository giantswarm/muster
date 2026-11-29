package metatools

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/giantswarm/muster/v5/internal/api"
)

// RefuseOutsideToolset implements api.ToolsetGate with call_tool's check: a
// call outside a toolset bounding the request (the session's bound toolset,
// the X-Muster-Toolset header within it) is refused with the same words, and
// logged the same way. A request no toolset bounds is never refused.
func (a *Adapter) RefuseOutsideToolset(ctx context.Context, name string, args map[string]any) error {
	handler, errResult := a.provider.getHandler()
	if errResult != nil {
		return resultError(errResult)
	}
	cat, errResult := a.provider.scope(ctx, handler)
	if errResult != nil {
		return resultError(errResult)
	}
	if refusal := cat.refuse(ctx, name, args); refusal != nil {
		return resultError(refusal)
	}
	return nil
}

// resultError is the error carrying an error result's text.
func resultError(result *api.CallToolResult) error {
	parts := make([]string, 0, len(result.Content))
	for _, c := range result.Content {
		parts = append(parts, fmt.Sprint(c))
	}
	return errors.New(strings.Join(parts, "\n"))
}

var _ api.ToolsetGate = (*Adapter)(nil)
