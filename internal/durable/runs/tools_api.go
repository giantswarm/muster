package runs

import (
	"context"
	"errors"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/muster/v5/internal/api"
)

// errNoAggregator is the error of a call made before the aggregator is
// registered; it classifies as transient.
var errNoAggregator = errors.New("the aggregator is not available")

// APITools is the production Tools: it resolves through the registered
// api.ServerToolResolver and calls through the registered aggregator, as
// muster itself.
type APITools struct{}

// Resolve implements Tools.
func (APITools) Resolve(server, tool string) (string, bool, bool) {
	r := api.GetServerToolResolver()
	if r == nil {
		return "", false, false
	}
	t, ok := r.ResolveServerTool(server, tool)
	if !ok {
		return "", false, false
	}
	return t.Exposed, t.ReadOnly, true
}

// CallTool implements Tools. muster calls as itself (api.WithMusterCaller),
// so it sees the servers of its own namespace. A tool whose server it may
// not see answers as a refusal naming why: retrying can't change that.
func (APITools) CallTool(ctx context.Context, exposed string, args map[string]any) (*mcp.CallToolResult, error) {
	agg := api.GetAggregator()
	if agg == nil {
		return nil, errNoAggregator
	}
	res, err := agg.CallToolInternal(api.WithMusterCaller(ctx), exposed, args)
	if errors.Is(err, api.ErrNotVisible) {
		return mcp.NewToolResultError(err.Error()), nil
	}
	return res, err
}

// Principal implements Tools: calls are made as muster itself.
func (APITools) Principal() string { return "" }

var _ Tools = APITools{}
