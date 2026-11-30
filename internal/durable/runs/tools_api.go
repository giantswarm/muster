package runs

import (
	"context"
	"errors"
	"fmt"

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
type APITools struct{}

// Resolve implements Tools.
func (t APITools) Resolve(ctx context.Context, namespace, server, tool string) (api.ServerTool, bool) {
	r := api.GetServerToolResolver()
	if r == nil {
		return api.ServerTool{}, false
	}
	resolved, ok := r.ResolveServerTool(namespace, server, tool)
	if ok {
		return resolved, true
	}
	// A server requiring per-session auth has no shared tools, so muster
	// itself cannot resolve it. Only the namespace's organization principal
	// acts on such a server.
	if !resolved.SessionAuth {
		return api.ServerTool{}, false
	}
	if _, hasPrincipal := t.Principal(namespace); !hasPrincipal {
		return api.ServerTool{}, false
	}
	// A server that serves the principal lists its tools, with their
	// annotations, to the principal: resolve the tool as it lists it.
	if listed, ok := t.resolveAsPrincipal(ctx, r, namespace, server, tool); ok {
		return listed, true
	}
	// Any other (a server that needs a person's sign-in, a listing that cannot
	// be had or lacks the tool) resolves by its exposed name, not read-only,
	// so live effectful calls reach CallToolInternal and receive its answer,
	// the permanent needs-person refusal for a sign-in, instead of retrying
	// as unresolved.
	return api.ServerTool{Exposed: resolved.Exposed, SessionAuth: true}, true
}

// resolveAsPrincipal resolves the tool as namespace's organization principal
// lists it, through the same principal context its calls are made with
// (ActAs). False when the resolver lists no principal's tools, the principal
// cannot act, or its listing does not name the tool.
func (t APITools) resolveAsPrincipal(ctx context.Context, r api.ServerToolResolver, namespace, server, tool string) (api.ServerTool, bool) {
	pr, ok := r.(api.PrincipalServerToolResolver)
	if !ok {
		return api.ServerTool{}, false
	}
	asPrincipal, _, err := t.ActAs(ctx, namespace)
	if err != nil {
		return api.ServerTool{}, false
	}
	return pr.ResolvePrincipalServerTool(asPrincipal, server, tool)
}

// CallTool implements Tools. A call whose ctx acts as the namespace's
// organization principal (ActAs) is made as that principal; any other call
// is muster calling as itself (api.WithMusterCaller), which sees the servers
// of muster's own namespace only. A tool whose server the caller may not see
// fails with an api.NotVisible error, which call.Classify takes as a
// refusal: retrying can't change it.
func (APITools) CallTool(ctx context.Context, exposed string, args map[string]any) (*mcp.CallToolResult, error) {
	agg := api.GetAggregator()
	if agg == nil {
		return nil, errNoAggregator
	}
	if _, asPrincipal := api.OrganizationPrincipalFromContext(ctx); !asPrincipal {
		ctx = api.WithMusterCaller(ctx)
	}
	return agg.CallToolInternal(ctx, exposed, args)
}

// organizationPrincipal is the one lookup of the organization principal
// configured for namespace, through api.GetOrganizationPrincipals: the
// principal the controller's calls and shared reads act as there, and the
// only principal the run tools accept for that namespace's runs. h is nil
// when no handler is registered.
func organizationPrincipal(namespace string) (h api.OrganizationPrincipalHandler, p api.OrganizationPrincipal, ok bool) {
	h = api.GetOrganizationPrincipals()
	if h == nil {
		return nil, api.OrganizationPrincipal{}, false
	}
	p, ok = h.PrincipalOf(namespace)
	return h, p, ok
}

// isOrganizationPrincipal reports whether p is the organization principal
// configured for namespace: the same namespace, Dex client and issuer.
func isOrganizationPrincipal(p api.OrganizationPrincipal, namespace string) bool {
	_, bound, ok := organizationPrincipal(namespace)
	return ok && p.Namespace == namespace && bound.Namespace == namespace && p.ClientID == bound.ClientID && p.Issuer == bound.Issuer
}

// Principal implements Tools: returns the organization principal's subject
// ("client:<id>") when namespace has one, else "" for muster itself.
func (APITools) Principal(namespace string) (string, bool) {
	_, p, ok := organizationPrincipal(namespace)
	if !ok {
		return "", false
	}
	return p.Subject(), true
}

// ActAs implements Tools: it is the single path the durable controller uses to
// act as an organization's principal, for both effectful calls and shared
// source reads. On failure it returns ctx as it was, with the namespace's
// configured principal when there is one, so a failed shared read is kept on
// the Observation of the authority it was made for.
func (APITools) ActAs(ctx context.Context, namespace string) (context.Context, api.OrganizationPrincipal, error) {
	h, bound, ok := organizationPrincipal(namespace)
	if h == nil {
		return ctx, api.OrganizationPrincipal{}, errors.New("organization principal is unavailable")
	}
	if !ok {
		return ctx, api.OrganizationPrincipal{}, fmt.Errorf("namespace %s has no organization principal configured", namespace)
	}
	asPrincipal, err := h.ActAs(ctx, namespace)
	if err != nil {
		return ctx, bound, err
	}
	// A context that acts as anyone but namespace's principal is never used.
	p, ok := api.OrganizationPrincipalFromContext(asPrincipal)
	if !ok || !isOrganizationPrincipal(p, namespace) {
		return ctx, bound, errors.New("organization principal context does not match namespace " + namespace)
	}
	return asPrincipal, p, nil
}

var _ Tools = APITools{}
