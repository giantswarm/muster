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
// api.ServerToolResolver, acts as the namespace's organization principal when
// one is configured (through api.GetOrganizationPrincipals), and calls through
// the registered aggregator.
type APITools struct {
	// MusterNamespace is muster's own namespace, used by Resolve when no
	// namespace is passed.
	MusterNamespace string
}

// Resolve implements Tools, resolving in muster's own namespace.
func (t APITools) Resolve(server, tool string) (string, bool, bool) {
	return t.ResolveInNamespace(t.MusterNamespace, server, tool)
}

// ResolveInNamespace implements Tools.
func (t APITools) ResolveInNamespace(namespace, server, tool string) (string, bool, bool) {
	r := api.GetServerToolResolver()
	if r == nil {
		return "", false, false
	}
	resolved, ok := r.ResolveServerTool(namespace, server, tool)
	if ok {
		return resolved.Exposed, resolved.ReadOnly, true
	}
	// A server requiring per-session auth has no shared tools, so muster
	// itself cannot resolve it. When the namespace has an organization
	// principal, return its exposed name with readOnly=false so live
	// effectful calls reach CallToolInternal and receive the permanent
	// needs-person refusal instead of retrying as unresolved.
	if resolved.SessionAuth {
		if _, hasPrincipal := t.Principal(namespace); hasPrincipal {
			return resolved.Exposed, false, true
		}
	}
	return "", false, false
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

// Principal implements Tools: returns the organization principal's subject
// ("client:<id>") when namespace has one, else "" for muster itself.
func (APITools) Principal(namespace string) (string, bool) {
	h := api.GetOrganizationPrincipals()
	if h == nil {
		return "", false
	}
	p, ok := h.PrincipalOf(namespace)
	if !ok {
		return "", false
	}
	return p.Subject(), true
}

// ActAs implements Tools: it is the single path the durable controller uses to
// act as an organization's principal, for both effectful calls and shared
// source reads.
func (APITools) ActAs(ctx context.Context, namespace string) (context.Context, api.OrganizationPrincipal, error) {
	h := api.GetOrganizationPrincipals()
	if h == nil {
		return ctx, api.OrganizationPrincipal{}, errors.New("organization principal is unavailable")
	}
	asPrincipal, err := h.ActAs(ctx, namespace)
	if err != nil {
		return ctx, api.OrganizationPrincipal{}, err
	}
	// A context that acts as anyone but namespace's principal is never used.
	p, ok := api.OrganizationPrincipalFromContext(asPrincipal)
	if !ok || p.Namespace != namespace {
		return ctx, api.OrganizationPrincipal{}, errors.New("organization principal context does not match namespace " + namespace)
	}
	return asPrincipal, p, nil
}

var _ Tools = APITools{}
