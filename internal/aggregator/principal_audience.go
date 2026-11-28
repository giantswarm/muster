package aggregator

import (
	"context"
	"fmt"

	"github.com/mark3labs/mcp-go/client/transport"

	"github.com/giantswarm/muster/v5/internal/api"
	internalmcp "github.com/giantswarm/muster/v5/internal/mcpserver"
	oauthstore "github.com/giantswarm/muster/v5/internal/oauth/store"
	"github.com/giantswarm/muster/v5/pkg/logging"
	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
)

// A server that sets spec.auth.principalAudience serves the organization
// principal of its namespace and no one else. muster reaches it only on the
// principal's own connection (its session's pooled client), with
// Authorization: Bearer <the principal's Dex token for the server's audience>
// on every request (api.OrganizationPrincipalHandler.TokenFor). It never
// connects to it for anyone else: a person, a delegated caller and muster
// itself are refused before any connection is opened or any token obtained.
//
// Whoever writes MCPServers in the namespace chooses the audience and the
// URL, so they are not enough: muster sends the principal's token for an
// audience only to a URL the platform lists for it
// (aggregator.oauth.server.principalAudiences). A server off the list is
// refused to the principal too, with the reason, before any connection or
// token; the service is Failed with the same reason.

// ShouldUsePrincipalToken reports whether muster reaches the server with the
// organization principal's token for the server's audience
// (spec.auth.principalAudience), and for the principal only.
func ShouldUsePrincipalToken(info *ServerInfo) bool {
	return info != nil && info.AuthConfig.ServesOrganizationPrincipal()
}

// principalOnlyRefusal returns why the caller of ctx may not use a server that
// serves the organization principal only: the caller is no organization
// principal, or it is and muster may not send its token for the server's
// audience to the server's URL (principalAudienceRefusal). It is nil for any
// other server, and for a principal the server is listed for, which sees such
// a server only in its own namespace (api.CallerVisibility).
func principalOnlyRefusal(ctx context.Context, info *ServerInfo) error {
	if !ShouldUsePrincipalToken(info) {
		return nil
	}
	if _, ok := api.OrganizationPrincipalFromContext(ctx); ok {
		return principalAudienceRefusal(info)
	}
	return fmt.Errorf("server %s serves the organization principal only", info.Name)
}

// principalAudienceRefusal returns why muster may not send the principal's
// token for the server's audience to the server's URL: the pair is not in
// aggregator.oauth.server.principalAudiences.
func principalAudienceRefusal(info *ServerInfo) error {
	return api.PrincipalAudienceRefusal(info.AuthConfig.PrincipalAudience, info.URL)
}

// refusePrincipalOnlyOwner returns the refusal of a call that resolves to no
// tool of the caller's when the server declared to own the name serves the
// organization principal only and the caller is none: a person never connects
// to it, so its tools are never theirs. nil when no such server owns the
// name, or the caller does not see it (the dispatch answers as for a missing
// tool then).
func (a *AggregatorServer) refusePrincipalOnlyOwner(ctx context.Context, toolName string, args map[string]any) error {
	owner, ok := a.registry.DeclaredOwnerOf(toolName, args)
	if !ok || !api.CallerVisibility(ctx).Sees(owner) {
		return nil
	}
	info, found := a.registry.GetServerInfo(owner)
	if !found {
		return nil
	}
	return principalOnlyRefusal(ctx, info)
}

// principalToken is the principal's Dex token for the server's audience, to
// be sent to the server's URL. A pair the platform does not list is refused
// here again, right before the token is asked for.
func principalToken(ctx context.Context, p api.OrganizationPrincipal, info *ServerInfo) (string, error) {
	principals := api.GetOrganizationPrincipals()
	if principals == nil {
		return "", fmt.Errorf("no organization principal is configured")
	}
	audience := info.AuthConfig.PrincipalAudience
	if err := principals.AudienceRefusal(audience, info.URL); err != nil {
		return "", err
	}
	return principals.TokenFor(ctx, p.Namespace, audience, info.URL)
}

// principalTokenHeaderFunc sends the principal's token for the server's
// audience on every request, renewed by TokenFor before it expires. Without
// one the request goes out without Authorization and the server refuses it.
func principalTokenHeaderFunc(p api.OrganizationPrincipal, info *ServerInfo) transport.HTTPHeaderFunc {
	audience := info.AuthConfig.PrincipalAudience
	return func(ctx context.Context) map[string]string {
		token, err := principalToken(ctx, p, info)
		if err != nil {
			logging.Warn("Aggregator", "No token of %s for %s (audience %s): %v", p.Subject(), info.Name, audience, err)
			return nil
		}
		return map[string]string{pkgoauth.HeaderAuthorization: pkgoauth.SchemeBearer + " " + token}
	}
}

// newPrincipalClient builds, uninitialized, the connection of the principal
// of ctx to a server that serves it. It obtains the first token now, so a
// principal muster cannot get a token for fails with Dex's reason and not
// with the server's 401.
func newPrincipalClient(ctx context.Context, info *ServerInfo) (*internalmcp.StreamableHTTPClient, error) {
	p, ok := api.OrganizationPrincipalFromContext(ctx)
	if !ok {
		return nil, principalOnlyRefusal(ctx, info)
	}
	if !p.Visibility().Sees(info.Name) {
		return nil, fmt.Errorf("server %s is not of namespace %s, the namespace of %s", info.Name, p.Namespace, p.Subject())
	}
	if _, err := principalToken(ctx, p, info); err != nil {
		return nil, err
	}
	headers, err := sessionHeaders(ctx, info)
	if err != nil {
		return nil, err
	}
	return internalmcp.NewStreamableHTTPClientWithHeaderFunc(info.URL, principalTokenHeaderFunc(p, info)).
		WithHeaders(headers).
		WithMeta(info.RequestMeta).
		WithTimeout(info.Timeout).
		WithMaxCallDuration(info.MaxCallDuration), nil
}

// EstablishConnectionAsPrincipal connects the session of the organization
// principal of ctx to a server that serves it, as a token-forwarding connect
// does for a person: it initializes the client, stores the server's tools,
// resources and prompts for the session and marks the session authenticated
// to the server. The caller pools the returned client.
func EstablishConnectionAsPrincipal(ctx context.Context, a *AggregatorServer, info *ServerInfo) (*ConnectionResult, error) {
	sessionID, sub, err := requireSessionContext(ctx, info.Name)
	if err != nil {
		return nil, err
	}
	if a.sessionConnectedHere(ctx, sessionID, info.Name) {
		return &ConnectionResult{ServerName: info.Name}, nil
	}
	client, err := newPrincipalClient(ctx, info)
	if err != nil {
		return nil, err
	}
	a.recordHandshakes(info.Name, client)
	if err := client.Initialize(ctx); err != nil {
		_ = client.Close()
		return nil, transportUnlessAuth(fmt.Errorf("connect as %s: %w", sub, err))
	}
	tools, err := client.ListTools(ctx)
	if err != nil {
		_ = client.Close()
		return nil, transportUnlessAuth(fmt.Errorf("list the tools as %s: %w", sub, err))
	}
	// Resources and prompts are optional: a server may offer neither.
	resources, _ := client.ListResources(ctx)
	prompts, _ := client.ListPrompts(ctx)
	if a.capabilityStore != nil {
		if err := a.capabilityStore.Set(ctx, sessionID, info.Name, &oauthstore.Capabilities{
			Tools: tools, Resources: resources, Prompts: prompts,
		}); err != nil {
			logging.Warn("Connection", "Failed to store capabilities for %s/%s: %v",
				logging.TruncateIdentifier(sessionID), info.Name, err)
		}
	}
	a.markSessionAuthenticatedTo(ctx, sessionID, info.Name)
	notifyMCPServerConnected(info.Name, "the organization principal's token")
	logging.Info("Connection", "%s connected to %s with its token for audience %s, %d tools",
		sub, info.Name, info.AuthConfig.PrincipalAudience, len(tools))
	return &ConnectionResult{
		ServerName:    info.Name,
		ToolCount:     len(tools),
		ResourceCount: len(resources),
		PromptCount:   len(prompts),
		Client:        client,
	}, nil
}

// connectPrincipalServers connects the principal's session, before a listing,
// to the servers of its namespace that serve it and that this replica holds
// no connection to for the session, so the listing shows their tools. A
// server whose connect failed for the principal is left to its backoff.
func (a *AggregatorServer) connectPrincipalServers(ctx context.Context, p api.OrganizationPrincipal) {
	if a.connPool == nil {
		return
	}
	view := p.Visibility()
	for name, info := range a.registry.GetAllServers() {
		if !ShouldUsePrincipalToken(info) || info.IsDown() || !view.Sees(name) {
			continue
		}
		if principalAudienceRefusal(info) != nil {
			continue // its service is Failed with the refusal
		}
		if _, pooled := a.connPool.Get(p.SessionID(), name); pooled {
			continue
		}
		if a.ssoTracker != nil {
			if _, failing := a.ssoTracker.activeFailure(p.Subject(), name); failing {
				continue
			}
		}
		a.connectSSOServer(ctx, info, a.getMusterIssuer())
	}
}
