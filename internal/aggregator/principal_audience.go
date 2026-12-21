package aggregator

import (
	"context"
	"fmt"

	"github.com/giantswarm/muster/v5/internal/api"
	internalmcp "github.com/giantswarm/muster/v5/internal/mcpserver"
	oauthstore "github.com/giantswarm/muster/v5/internal/oauth/store"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// A server that sets spec.auth.principalAudience is one for the organization
// principal of its namespace. muster reaches it on the principal's own
// connection (its session's pooled client), with Authorization: Bearer <the
// principal's Dex token for the server's audience> on every request
// (api.OrganizationPrincipalHandler.TokenFor). A person reaches it only when
// it names a provider App in spec.auth.grantApp, on the person's own
// connection with their grant of that App (grant_app.go); no Dex identity of
// a person ever goes to it. A delegated caller is a person here. muster
// itself, with no caller, is refused before any connection is opened or any
// token obtained.
//
// Whoever writes MCPServers in the namespace chooses the audience, the App
// and the URL, so they are not enough: muster sends the principal's token for
// an audience only to a URL the platform lists for it
// (aggregator.oauth.server.principalAudiences), and a person's grant of an App
// only to a URL the platform lists for the App
// (aggregator.providerApps[].serverURLs). A server off a list is refused, with
// the reason, before any connection, token or grant read; the service is
// Failed with the same reason.

// ShouldUsePrincipalToken reports whether the server is one for an
// organization's principal (spec.auth.principalAudience): muster reaches it
// with the principal's token for the server's audience, and a person only
// with their grant of its grantApp.
func ShouldUsePrincipalToken(info *ServerInfo) bool {
	return info != nil && info.AuthConfig.ServesOrganizationPrincipal()
}

// principalServerAccessRefusal returns why the caller of ctx may not use a
// server for an organization's principal: an organization principal whose
// token muster may not send there (principalServerRefusal), a person when the
// server names no grantApp or muster may not send the person's grant of it
// there (grantAppRefusal), or a call with no person at all. It is nil for any
// other server, for a principal the server is listed for, which sees such a
// server only in its own namespace (api.CallerVisibility), and for a person
// who reaches it with their grant.
func principalServerAccessRefusal(ctx context.Context, info *ServerInfo) error {
	if !ShouldUsePrincipalToken(info) {
		return nil
	}
	if p, ok := api.OrganizationPrincipalFromContext(ctx); ok {
		return principalServerRefusal(p, info)
	}
	if grantAppOf(info) == "" {
		return noPersonCredential(info)
	}
	if getUserSubjectFromContext(ctx) == "" {
		return fmt.Errorf("server %s is reached with a person's grant of provider App %s, and this call has no person", info.Name, grantAppOf(info))
	}
	return grantAppRefusal(info)
}

// noPersonCredential is the refusal of a person's call to a server for an
// organization's principal that names no grantApp: muster has no credential
// to send it for the person, and says how the server gets one.
func noPersonCredential(info *ServerInfo) error {
	return fmt.Errorf("server %s has no credential for a person: muster reaches it with the organization principal's token only. "+
		"To let the people who see it reach it with their own grant, set spec.auth.grantApp to a provider App whose serverURLs list its URL", info.Name)
}

// principalAudienceRefusal returns why muster may not send the principal's
// token for the server's audience to the server's URL: the pair is not in
// aggregator.oauth.server.principalAudiences.
func principalAudienceRefusal(info *ServerInfo) error {
	return api.PrincipalAudienceRefusal(info.AuthConfig.PrincipalAudience, info.URL)
}

// refusePrincipalServerOwner returns the refusal of a call that resolves to
// no tool of the caller's when the server declared to own the name is one for
// an organization's principal the caller may not use
// (principalServerAccessRefusal): its tools are never theirs. nil when no such
// server owns the name, or the caller does not see it (the dispatch answers as
// for a missing tool then).
func (a *AggregatorServer) refusePrincipalServerOwner(ctx context.Context, toolName string, args map[string]any) error {
	owner, ok := a.registry.DeclaredOwnerOf(toolName, args)
	if !ok || !api.CallerVisibility(ctx).Sees(owner) {
		return nil
	}
	info, found := a.registry.GetServerInfo(owner)
	if !found {
		return nil
	}
	return principalServerAccessRefusal(ctx, info)
}

// newPrincipalClient builds, uninitialized, the connection of the principal
// of ctx to a server that serves it. The transport obtains a token for each request
// and propagates an issuance failure before sending anything.
func newPrincipalClient(ctx context.Context, info *ServerInfo) (*internalmcp.StreamableHTTPClient, error) {
	p, ok := api.OrganizationPrincipalFromContext(ctx)
	if !ok {
		return nil, fmt.Errorf("server %s is reached with the organization principal's token by its principal alone", info.Name)
	}
	if !p.Visibility().Sees(info.Name) {
		return nil, fmt.Errorf("server %s is not of namespace %s, the namespace of %s", info.Name, p.Namespace, p.Subject())
	}
	if err := principalAudienceRefusal(info); err != nil {
		return nil, err
	}
	headers, err := sessionHeaders(ctx, info)
	if err != nil {
		return nil, err
	}
	audience := info.AuthConfig.PrincipalAudience
	tokenFor := func(ctx context.Context, serverURL string) (string, error) {
		principals := api.GetOrganizationPrincipals()
		if principals == nil {
			return "", api.PrincipalAudienceNotAllowed(audience, serverURL)
		}
		return principals.TokenFor(ctx, p.Namespace, audience, serverURL)
	}
	// Resolve the first credential before starting MCP protocol negotiation.
	// Dex failures then reach the caller directly and incur one grant attempt.
	if _, err := tokenFor(ctx, info.URL); err != nil {
		return nil, err
	}
	return internalmcp.NewBearerHTTPClient(info.URL, headers, info.RequestMeta, api.ServerTransport(info.Name), tokenFor).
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
	tools, err := listConnectorTools(ctx, client)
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
	for name, info := range a.registry.GetAllServers() {
		a.connectPrincipalServer(ctx, p, name, info)
	}
}

// connectPrincipalServer connects the principal's session to the server name
// when it serves the principal, is up, is of the principal's namespace and
// this replica holds no connection to it for the session. A server whose
// connect failed for the principal is left to its backoff.
func (a *AggregatorServer) connectPrincipalServer(ctx context.Context, p api.OrganizationPrincipal, name string, info *ServerInfo) {
	if a.connPool == nil || !ShouldUsePrincipalToken(info) || info.IsDown() || !p.Visibility().Sees(name) {
		return
	}
	if principalAudienceRefusal(info) != nil {
		return // its service is Failed with the refusal
	}
	if _, pooled := a.connPool.Get(p.SessionID(), name); pooled {
		return
	}
	if a.ssoTracker != nil {
		if _, failing := a.ssoTracker.activeFailure(p.Subject(), name); failing {
			return
		}
	}
	a.connectSSOServer(ctx, info, a.getMusterIssuer())
}
