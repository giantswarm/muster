package aggregator

import (
	"context"
	"encoding/json"
	"sort"
	"sync"
	"time"

	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/config"
	"github.com/giantswarm/muster/v5/pkg/logging"

	"github.com/mark3labs/mcp-go/mcp"
)

// AuthStatusResourceURI is the URI for the auth status MCP resource.
// This resource provides real-time authentication status for all MCP servers.
const AuthStatusResourceURI = "auth://status"

// registerAuthStatusResource registers the auth://status resource with the MCP server.
// This resource is polled by the agent to get current auth state for all servers.
func (a *AggregatorServer) registerAuthStatusResource() {
	a.mu.RLock()
	mcpServer := a.mcpServer
	a.mu.RUnlock()

	if mcpServer == nil {
		logging.Warn("Aggregator", "Cannot register auth status resource: MCP server not initialized")
		return
	}

	// Create the resource
	resource := mcp.NewResource(
		AuthStatusResourceURI,
		"Authentication status for all MCP servers. Provides information about which servers require authentication and their OAuth issuer URLs for SSO detection.",
	)

	// Add the resource with its handler
	mcpServer.AddResource(resource, a.handleAuthStatusResource)
	logging.Info("Aggregator", "Registered auth://status resource")
}

// handleAuthStatusResource handles requests for the auth://status resource.
// It returns the authentication status of all registered MCP servers.
//
// IMPORTANT: Per issue #292, this handler uses the SessionAuthStore as the
// source of truth for per-user auth state, NOT the MCPServer CRD status.
//
// Status determination (per issue #292):
//   - Infrastructure availability: From aggregator's internal registry (reachable, unreachable)
//   - Per-user auth/connection: From SessionAuthStore (connected, auth_required, etc.)
//
// The MCPServer CRD State only reflects infrastructure state (Running/Connected/Failed/etc.),
// while this resource shows the per-user state.
//
// The read starts no SSO connect: a server that forwards or exchanges the
// person's token connects when its tools are first used. It does connect the
// session to a subject-scoped server whose grant the person already holds, as
// a listing does, so that server is reported connected.
func (a *AggregatorServer) handleAuthStatusResource(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
	response := a.sessionAuthStatus(ctx)
	data, err := json.Marshal(response)
	if err != nil {
		return nil, err
	}

	return []mcp.ResourceContents{
		mcp.TextResourceContents{
			URI:      AuthStatusResourceURI,
			MIMEType: "application/json",
			Text:     string(data),
		},
	}, nil
}

// sessionAuthStatus is the caller's state on every registered server, as
// auth://status and core_auth_status report it.
func (a *AggregatorServer) sessionAuthStatus(ctx context.Context) pkgoauth.AuthStatusResponse {
	sub := getUserSubjectFromContext(ctx)
	sessionID := getSessionIDFromContext(ctx)
	hasSession := sub != "" && sessionID != ""
	if !hasSession {
		logging.Warn("Aggregator", "handleAuthStatusResource: missing session context (hasSub=%t, hasSessionID=%t) — returning infrastructure-level status only",
			sub != "", sessionID != "")
	}

	servers := a.registry.GetAllServers()
	// A server the caller may not see is not in the status at all.
	view := api.CallerVisibility(ctx)
	if view.Restricted() {
		for name := range servers {
			if !view.Sees(name) {
				delete(servers, name)
			}
		}
	}
	// Nor is a server for an organization's principal the caller may not
	// use: one without a credential for a person, or off the platform's
	// lists.
	for name, info := range servers {
		if principalServerAccessRefusal(ctx, info) != nil {
			delete(servers, name)
		}
	}
	// Nor is a server outside the toolsets bounding the request.
	if shows, scoped := api.ToolsetShows(ctx); scoped {
		for name := range servers {
			if !shows(name) {
				delete(servers, name)
			}
		}
	}
	suspended := suspendedServers(ctx, servers)
	// Evaluated only for a server awaiting a grant: the check logs every
	// refusal, and most reads have none to report.
	signInRefusal := sync.OnceValue(func() error { return api.SignInCheckRefusal(ctx) })
	if hasSession {
		a.awaitGrantAdoptions(ctx, sessionID, servers)
		// A grant the person completed after the session's start, through
		// another server of the same issuer or another session, connects the
		// session as a listing would, so the status reports it connected.
		a.adoptSubjectGrants(ctx, sessionID, sub)
	}
	response := pkgoauth.AuthStatusResponse{
		Servers:      make([]pkgoauth.ServerAuthStatus, 0, len(servers)),
		Notice:       view.Reason,
		ProviderApps: NewAuthToolProvider(a).providerAppStatuses(ctx, sessionID, sub, false),
	}

	for name, info := range servers {
		usesTokenExchange := ShouldUseTokenExchange(info)
		usesTokenForwarding := ShouldUseTokenForwarding(info)

		ssoAttemptFailed := false
		if hasSession && a.ssoTracker != nil && (usesTokenExchange || usesTokenForwarding) {
			ssoAttemptFailed = a.ssoTracker.HasSSOFailed(sub, name)
		}

		var serverStatus pkgoauth.SessionServerStatus
		var appGrantError string
		appGrant := reachedWithGrant(ctx, info)
		if hasSession && appGrant {
			serverStatus, appGrantError = a.appGrantStatus(ctx, sub, sessionID, info)
		} else if hasSession {
			serverStatus = a.determineSessionAuthStatus(sub, sessionID, name, info)
		} else if info.RequiresSessionAuth() {
			serverStatus = pkgoauth.SessionServerStatusAuthRequired
		} else if info.IsConnected() {
			serverStatus = pkgoauth.SessionServerStatusConnected
		} else {
			serverStatus = pkgoauth.SessionServerStatusDisconnected
		}

		status := pkgoauth.ServerAuthStatus{
			Name:                   name,
			Status:                 serverStatus,
			Kind:                   serverAuthKind(info),
			GrantScope:             serverGrantScope(info),
			Suspended:              suspended[name],
			TokenForwardingEnabled: usesTokenForwarding,
			TokenExchangeEnabled:   usesTokenExchange,
			SSOAttemptFailed:       ssoAttemptFailed,
		}
		// The recorded reason is the failed attempt's own account (the connect
		// error with the forwarded token's iss/aud and the backend's
		// WWW-Authenticate error_description), so a client can show *why*
		// SSO failed instead of pointing at an administrator in general.
		if ssoAttemptFailed && serverStatus != pkgoauth.SessionServerStatusConnected {
			status.Error = a.ssoTracker.SSOFailureReason(sub, name)
		}
		if appGrant {
			// A person reaches the server with their grant of its App, which
			// belongs to them: core_auth_login grants the App.
			status.Kind = pkgoauth.ServerAuthKindGrant
			status.GrantScope = api.GrantScopeSubject
			status.App = grantAppOf(info)
			status.Error = appGrantError
		}

		switch status.Status {
		case pkgoauth.SessionServerStatusAuthRequired, pkgoauth.SessionServerStatusReauthRequired:
			if app, ok := a.providerApps.get(status.App); ok {
				status.Issuer = app.Issuer
				status.Scope = app.Scopes
			} else if authInfo := info.GetAuthInfo(); authInfo != nil {
				status.Issuer = authInfo.Issuer
				status.Scope = authInfo.Scope
			} else {
				status.Issuer = api.IssuerURL(knownServerIssuer(info))
			}
			// core_auth_login refuses SSO servers in every state, so it is
			// only advertised where it can succeed: an SSO server's
			// reauth_required is fixed by re-authenticating to muster.
			// A sign-in the check cannot pass for this session is refused by
			// core_auth_login, so none is advertised and error says why.
			if status.Kind == pkgoauth.ServerAuthKindGrant {
				if refusal := signInRefusal(); refusal != nil {
					status.Error = signInCheckRefusedMessage(name, refusal)
				} else {
					status.AuthTool = "core_auth_login"
				}
			}
		}

		response.Servers = append(response.Servers, status)
	}

	sort.Slice(response.Servers, func(i, j int) bool { return response.Servers[i].Name < response.Servers[j].Name })

	logging.Debug("Aggregator", "Returning auth status for %d servers (sub=%s)",
		len(response.Servers), sub)

	return response
}

// serverAuthKind says how a person comes to use the server: with a grant of
// their own (core_auth_login), with their muster sign-in (token forwarding or
// exchange), or without any credential.
func serverAuthKind(info *ServerInfo) pkgoauth.ServerAuthKind {
	switch {
	case ShouldUseTokenExchange(info) || ShouldUseTokenForwarding(info):
		return pkgoauth.ServerAuthKindSSO
	case needsGrant(info):
		return pkgoauth.ServerAuthKindGrant
	default:
		return pkgoauth.ServerAuthKindNone
	}
}

// needsGrant reports whether the server is reached with a grant the person
// obtains through core_auth_login: a server registered for interactive
// authentication (only those carry an AuthConfig) that neither forwards nor
// exchanges the person's muster token, nor is one for an organization's
// principal (whose grant, for a person, is a provider App's: appGrantStatus).
func needsGrant(info *ServerInfo) bool {
	return info.RequiresSessionAuth() && !ShouldUseTokenExchange(info) && !ShouldUseTokenForwarding(info) && !ShouldUsePrincipalToken(info)
}

// serverGrantScope is whom a grant for the server belongs to: "subject" when
// muster files it under the person (effectiveSubjectScoped: the spec of a
// pinned issuer says subject, or a discovered issuer is known and pinned
// subject-scoped), "session" for any other grant, empty for a server without
// one.
func serverGrantScope(info *ServerInfo) string {
	if !needsGrant(info) {
		return ""
	}
	if effectiveSubjectScoped(info) {
		return api.GrantScopeSubject
	}
	return api.GrantScopeSession
}

// awaitGrantAdoptions waits for the session's fan-out to finish with the
// servers it connects with the person's existing grant, so the status reports
// their outcome (connected, or auth_required without a grant) and not the
// moment before it. A grant adoption is one store read, or one connect when the
// person holds a grant. SSO connects are not waited for: they can take up to
// initSSOTimeout, and the status reports them as sso_pending.
func (a *AggregatorServer) awaitGrantAdoptions(ctx context.Context, sessionID string, servers map[string]*ServerInfo) {
	for name, info := range servers {
		if ShouldUseTokenExchange(info) || ShouldUseTokenForwarding(info) {
			continue
		}
		a.awaitServerBootstrap(ctx, sessionID, name)
	}
}

// determineSessionAuthStatus determines the auth/connection status for a specific
// user and server combination.
//
// Per issue #292, this function uses the CapabilityStore as the primary source
// of truth for per-user state:
//   - If server infrastructure is unreachable -> "unreachable" (no auth possible)
//   - If the server's service is down otherwise -> "disconnected" (nothing to use)
//   - If user has cached capabilities (tools) -> "connected"
//   - If server requires auth and user hasn't authenticated -> "auth_required"
//   - If server doesn't require auth and is reachable -> "connected"
//
// This cleanly separates:
//   - Infrastructure state (CRD State: Running/Connected/Failed/etc.)
//   - Per-user state (this function: connected/auth_required/etc.)
func (a *AggregatorServer) determineSessionAuthStatus(sub, sessionID, serverName string, info *ServerInfo) pkgoauth.SessionServerStatus {
	// Handle unreachable servers first - no auth possible
	if info.GetStatus() == api.StateUnreachable {
		return pkgoauth.SessionServerStatusUnreachable
	}

	// A server whose service is down serves nothing, whatever the session's
	// auth mark says: the mark and the cached capabilities outlive a stop (a
	// deactivation, a failed probe) so that the session finds its tools again
	// when the server is back. Until then the tool list withholds the server
	// (sessionToolContribution, #1162), and so does this status — a
	// "connected" here with an empty tool list sent people signing in to a
	// deactivated server (#1211).
	if info.IsDown() {
		return pkgoauth.SessionServerStatusDisconnected
	}

	if a.authStore != nil {
		authenticated, _ := a.authStore.IsAuthenticated(context.Background(), sessionID, serverName)
		if authenticated {
			logging.Debug("Aggregator", "Session %s is authenticated to %s", logging.TruncateIdentifier(sessionID), serverName)
			return pkgoauth.SessionServerStatusConnected
		}
	}

	// No cached capabilities - check infrastructure state. A server that needs
	// the person's grant needs it whether or not the registry entry learned
	// its issuer yet: an entry rebuilt from the service's own data carries no
	// AuthInfo until a login discovers it, and was reported disconnected.
	if info.RequiresSessionAuth() && (info.GetAuthInfo() != nil || needsGrant(info)) {
		isSSO := ShouldUseTokenExchange(info) || ShouldUseTokenForwarding(info)

		// The session's fan-out is still connecting the SSO server (a sign-in
		// does not wait for it): the read answers now, with the true state.
		// Servers it connects with the person's grant were waited for by the
		// caller (handleAuthStatusResource).
		if isSSO {
			if a.connects.connecting(sessionServer{sessionID: sessionID, server: serverName}) {
				return pkgoauth.SessionServerStatusSSOPending
			}
		}

		if isSSO && a.ssoTracker != nil {
			// A refused fresh token is retried by muster on its own: the
			// person waits, signing in again cannot help.
			if a.ssoTracker.HasSSOFreshTokenRefused(sub, serverName) {
				return pkgoauth.SessionServerStatusSSOPending
			}
			// A transport failure says nothing about the person's
			// credential: re-authenticating cannot help, the backend is
			// retried on the short transport backoff.
			if a.ssoTracker.HasSSOTransportFailed(sub, serverName) {
				return pkgoauth.SessionServerStatusUnreachable
			}
			if a.ssoTracker.HasSSOFailed(sub, serverName) {
				// SSO was attempted and the credential was refused: the
				// backend answered 401 or the upstream refresh chain is
				// broken (e.g. Dex -> GitHub returned 401). Return
				// reauth_required so the agent can prompt re-authentication
				// rather than the generic auth_required which might imply
				// initial setup.
				return pkgoauth.SessionServerStatusReauthRequired
			}
			if a.ssoTracker.IsSSOPendingWithinTimeout(sub, serverName) {
				return pkgoauth.SessionServerStatusSSOPending
			}
		}
		return pkgoauth.SessionServerStatusAuthRequired
	}

	// Server is connected at infrastructure level (global client exists)
	if info.IsConnected() {
		return pkgoauth.SessionServerStatusConnected
	}

	return pkgoauth.SessionServerStatusDisconnected
}

// getMusterIssuer returns the OAuth issuer URL configured for muster's OAuth server.
// This is used for SSO token forwarding - the issuer identifies the ID token source.
// When users authenticate to muster via `muster auth login`, this issuer is used to
// retrieve their ID token for forwarding to SSO-enabled downstream servers.
//
// The issuer is determined from the OAuth provider configuration:
//   - For Dex provider: returns Dex.IssuerURL (the upstream IdP's issuer)
//   - For other providers: returns BaseURL (muster's own URL as issuer)
//
// Returns empty string if OAuth is not enabled or not configured.
func (a *AggregatorServer) getMusterIssuer() string {
	if !a.config.OAuthServer.Enabled || a.config.OAuthServer.Config == nil {
		return ""
	}

	// The config is stored as interface{}, cast to the actual config type
	cfg, ok := a.config.OAuthServer.Config.(config.OAuthServerConfig)
	if !ok {
		// Log at warn level since this indicates a potential configuration issue
		logging.Warn("Aggregator", "OAuthServer.Config type assertion failed: got %T, expected config.OAuthServerConfig",
			a.config.OAuthServer.Config)
		return ""
	}

	// For Dex provider, the issuer is the Dex server's URL, not muster's base URL.
	// Tokens are stored with the Dex issuer URL, so we need to use that for lookups.
	if cfg.Provider == "dex" && cfg.Dex.IssuerURL != "" {
		return cfg.Dex.IssuerURL
	}

	// For other providers (or fallback), use muster's base URL as the issuer
	return cfg.BaseURL
}

// storeIDTokenForSSO persists the muster-level ID token in the OAuth proxy
// token store so background headerFunc closures can resolve it for SSO token
// forwarding.
//
// The token is muster's own ID token, always a JWT issued by mcp-oauth and
// already validated by upstream middleware — it must carry an `exp`. If we
// can't parse one out, the token is malformed and we refuse to store it
// rather than land a never-expiring entry (IsExpiredWithMargin treats a zero
// ExpiresAt as immortal).
func (a *AggregatorServer) storeIDTokenForSSO(familyID, userID, idToken string) {
	if idToken == "" || familyID == "" {
		return
	}
	musterIssuer := a.getMusterIssuer()
	if musterIssuer == "" {
		return
	}
	exp, err := pkgoauth.Expiry(idToken)
	if err != nil {
		logging.Warn("OAuth",
			"storeIDTokenForSSO: refusing to store ID token without parseable JWT exp (familyID=%s, issuer=%s): %v; SSO forwarding will require re-auth",
			logging.TruncateIdentifier(familyID), musterIssuer, err)
		return
	}
	if oh := api.GetOAuthHandler(); oh != nil && oh.IsEnabled() {
		api.StoreLoginIDToken(oh, familyID, userID, musterIssuer, idToken, exp)
	}
}

// handleUpstreamRefreshFailure is called when the upstream token refresh chain
// is detected as broken (e.g. Dex -> GitHub returns 401, or the refreshed token
// has no ID token). It evicts all pooled SSO connections for the session to stop
// mcp-go's infinite 1-second retry loop, and clears the session's auth store
// entries so auth://status reports reauth_required instead of connected.
//
// This is safe to call multiple times for the same session; all operations are
// idempotent (evicting an empty pool is a no-op, revoking a revoked session is
// a no-op).
func (a *AggregatorServer) handleUpstreamRefreshFailure(sessionID, userID, reason string) {
	logging.Warn("Aggregator", "SSO: Upstream refresh failure detected for session %s (user %s): %s",
		logging.TruncateIdentifier(sessionID), logging.TruncateIdentifier(userID), reason)

	// Revoke before the eviction: what the eviction tells (a relayed
	// resource subscription) re-checks the session's access.
	if a.authStore != nil {
		if err := a.authStore.RevokeSession(context.Background(), sessionID); err != nil {
			logging.Warn("Aggregator", "SSO: Failed to revoke auth session %s after refresh failure: %v",
				logging.TruncateIdentifier(sessionID), err)
		}
	}

	if a.connPool != nil {
		a.connPool.EvictSession(sessionID)
		logging.Info("Aggregator", "SSO: Evicted pooled connections for session %s due to refresh failure",
			logging.TruncateIdentifier(sessionID))
	}

	// Clear the stored ID token so headerFunc closures don't keep resolving
	// stale tokens from the OAuth proxy store.
	musterIssuer := a.getMusterIssuer()
	if musterIssuer != "" {
		if oh := api.GetOAuthHandler(); oh != nil && oh.IsEnabled() {
			oh.ClearTokenByIssuer(sessionID, musterIssuer)
		}
	}

	// Mark all SSO servers as failed for this user so beginSessionBootstrap
	// doesn't immediately retry with expired credentials.
	if a.ssoTracker != nil && userID != "" {
		servers := a.registry.GetAllServers()
		for _, info := range servers {
			if ShouldUseTokenExchange(info) || ShouldUseTokenForwarding(info) {
				a.ssoTracker.MarkSSOFailedWithReason(userID, info.Name, "upstream token refresh failed: "+reason)
			}
		}
	}
}

// getMusterIssuerWithFallback returns the OAuth issuer URL, with a fallback to
// finding any token in the session that has an ID token.
//
// This is useful when we need to determine the issuer for a specific session
// but the configuration might not be explicitly set. The fallback searches
// the OAuth proxy token store for any token with an ID token.
//
// Args:
//   - sessionID: The session ID (token family) to search for fallback tokens
//
// Returns the issuer URL, or empty string if none can be determined.
func (a *AggregatorServer) getMusterIssuerWithFallback(sessionID string) string {
	if issuer := a.getMusterIssuer(); issuer != "" {
		return issuer
	}

	oauthHandler := api.GetOAuthHandler()
	if oauthHandler == nil || !oauthHandler.IsEnabled() {
		return ""
	}

	fullToken := oauthHandler.FindTokenWithIDToken(sessionID)
	if fullToken != nil && fullToken.Issuer != "" {
		logging.Debug("Aggregator", "Using fallback issuer from session token: %s", fullToken.Issuer)
		return fullToken.Issuer
	}

	return ""
}

// initSSOTimeout bounds a session's SSO fan-out. Connects that exceed it are
// cancelled; the fan-out reports itself finished at the latest
// ssoBootstrapGrace later.
const initSSOTimeout = 15 * time.Second

// ssoPoolMissNeedingInit reports whether any SSO server (token-exchange or
// token-forwarding) has a pool miss for sessionID that is not already covered
// by an in-flight exchange or an unexpired failure backoff window. For each
// qualifying server it atomically claims the pending slot via
// MarkSSOPendingIfNotPending, so concurrent onAuthenticated calls for the same
// session do not spawn redundant beginSessionBootstrap fan-outs. Servers whose
// last exchange failed are skipped until their backoff expires, so a
// persistently failing exchange retries on the tracker's backoff schedule
// instead of on every request.
//
// Pending slots are keyed by user subject while the connection pool is keyed
// by session: when two sessions of the same user both have a pool miss, the
// second session's re-init is deferred until the first exchange clears the
// slot or the pending timeout expires.
func (a *AggregatorServer) ssoPoolMissNeedingInit(userID, sessionID string) bool {
	return a.ssoPoolMissNeedingInitOf(userID, sessionID, nil)
}

// ssoPoolMissNeedingInitOf is ssoPoolMissNeedingInit over the servers sees
// accepts (every server when nil): a server the session may not see is never
// connected, so it takes no pending slot the fan-out would never clear.
func (a *AggregatorServer) ssoPoolMissNeedingInitOf(userID, sessionID string, sees func(string) bool) bool {
	if a.connPool == nil || a.registry == nil {
		return false
	}
	found := false
	for _, info := range a.registry.GetAllServers() {
		if !info.RequiresSessionAuth() || (sees != nil && !sees(info.Name)) {
			continue
		}
		if !ShouldUseTokenExchange(info) && !ShouldUseTokenForwarding(info) {
			continue
		}
		if _, ok := a.connPool.Get(sessionID, info.Name); ok {
			continue
		}
		if a.ssoTracker != nil {
			if a.ssoTracker.HasSSOFailed(userID, info.Name) {
				continue
			}
			if !a.ssoTracker.MarkSSOPendingIfNotPending(userID, info.Name) {
				continue
			}
		}
		found = true
	}
	return found
}

// establishSSOConnection attempts to establish an SSO connection to a single server.
// This is called on demand when a cache miss is detected for an SSO-enabled server
// (token forwarding or token exchange). Manual-auth servers use core_auth_login instead.
//
// This method is safe against concurrent calls. It checks the AuthStore before
// attempting connection and skips if the session is already authenticated. It
// reports how the attempt ended and logs the connect's duration, so a
// session's fan-out can name its slowest server.
func (a *AggregatorServer) establishSSOConnection(
	ctx context.Context,
	serverInfo *ServerInfo,
	musterIssuer string,
) ssoConnectOutcome {
	start := time.Now()
	sessionID := getSessionIDFromContext(ctx)
	sub := getUserSubjectFromContext(ctx)
	if sessionID == "" || sub == "" {
		logging.Warn("Aggregator", "SSO: skipping connection to %s — no session context (hasSessionID=%t, hasSub=%t)",
			serverInfo.Name, sessionID != "", sub != "")
		return ssoConnectFailed
	}
	// The person's token never reaches a server they may not see.
	if refuseUnseenServer(ctx, serverInfo.Name, "SSO connect") {
		return ssoConnectFailed
	}
	if _, delegated := api.DelegatedCallerFromContext(ctx); delegated {
		if err := delegatedForwardRefusal(serverInfo); err != nil {
			logging.Info("Aggregator", "SSO: not connecting a delegated caller: %v", err)
			return ssoConnectFailed
		}
	}
	if p, ok := api.OrganizationPrincipalFromContext(ctx); ok {
		if err := principalServerRefusal(p, serverInfo); err != nil {
			logging.Info("Aggregator", "SSO: not connecting an organization principal: %v", err)
			return ssoConnectFailed
		}
	}
	if err := principalServerAccessRefusal(ctx, serverInfo); err != nil {
		logging.Info("Aggregator", "SSO: not connecting: %v", err)
		return ssoConnectFailed
	}

	// Guard against concurrent SSO connection attempts for the same session+server.
	// markedWithoutClient: the shared auth store says the session is
	// authenticated to the server, this replica's pool holds no client for it.
	markedWithoutClient := false
	if a.authStore != nil {
		authenticated, _ := a.authStore.IsAuthenticated(ctx, sessionID, serverInfo.Name)
		if authenticated {
			// For SSO servers, verify the conn pool has a live client. The auth
			// store is shared (Valkey) while the pool is this replica's: after a
			// pod restart, or on a replica other than the one that connected the
			// session, the mark is there and the client is not. The connection is
			// established here as well; the mark stays while it is, because
			// another replica may serve the session with it, and auth://status
			// read there would otherwise ask for a sign-in that is under way.
			if (ShouldUseTokenExchange(serverInfo) || ShouldUseTokenForwarding(serverInfo) || ShouldUsePrincipalToken(serverInfo)) && a.connPool != nil {
				_, poolHit := a.connPool.Get(sessionID, serverInfo.Name)
				markedWithoutClient = !poolHit
			}
			if !markedWithoutClient {
				logging.Debug("Aggregator", "SSO: Session %s already authenticated to %s, skipping SSO",
					logging.TruncateIdentifier(sessionID), serverInfo.Name)
				if a.ssoTracker != nil {
					a.ssoTracker.ClearSSOPending(sub, serverInfo.Name)
				}
				return ssoAlreadyConnected
			}
			logging.Info("Aggregator", "SSO: Session %s authenticated to %s in auth store but pool miss, connecting on this replica",
				logging.TruncateIdentifier(sessionID), serverInfo.Name)
		}
	}

	var result *ConnectionResult
	var err error
	var ssoMethod string

	// Token exchange takes precedence over token forwarding
	switch {
	case ShouldUsePrincipalToken(serverInfo) && reachedWithGrant(ctx, serverInfo):
		result, err = EstablishConnectionWithAppGrant(ctx, a, serverInfo)
		ssoMethod = "the person's grant of provider App " + grantAppOf(serverInfo)
	case ShouldUsePrincipalToken(serverInfo):
		result, err = EstablishConnectionAsPrincipal(ctx, a, serverInfo)
		ssoMethod = "the organization principal's token"
	case ShouldUseTokenExchange(serverInfo):
		result, err = EstablishConnectionWithTokenExchange(
			ctx, a, serverInfo, musterIssuer,
		)
		ssoMethod = tokenExchangeMethod(serverInfo)
	default:
		result, err = EstablishConnectionWithTokenForwarding(
			ctx, a, serverInfo, musterIssuer,
		)
		ssoMethod = "token forwarding"
	}

	// Clear pending state regardless of outcome.
	if a.ssoTracker != nil {
		a.ssoTracker.ClearSSOPending(sub, serverInfo.Name)
	}

	if err == nil && result != nil {
		if result.Client != nil && a.connPool != nil {
			a.connPool.PutWithExpiry(sessionID, serverInfo.Name, result.Client, result.TokenExpiry)
			if result.ExchangedToken != "" {
				a.connPool.SetExchangedToken(sessionID, serverInfo.Name, result.ExchangedToken)
			}
		}
		logging.Info("Aggregator", "SSO: Connected user %s to SSO server %s via %s in %.3fs",
			logging.TruncateIdentifier(sub), serverInfo.Name, ssoMethod, time.Since(start).Seconds())
		a.notifySubjectCapabilitiesChanged(sub, result)
		return ssoConnected
	}

	if result != nil && result.Client != nil {
		_ = result.Client.Close()
	}
	logging.Warn("Aggregator", "SSO: Connection to %s failed for user %s after %.3fs: %v",
		serverInfo.Name, logging.TruncateIdentifier(sub), time.Since(start).Seconds(), err)

	// The mark the connect found no client for describes a connection this
	// attempt could not make: it goes, so the status tells what failed.
	if markedWithoutClient {
		if rerr := a.authStore.Revoke(ctx, sessionID, serverInfo.Name); rerr != nil {
			logging.Warn("Aggregator", "SSO: Failed to revoke auth state for %s after the failed connect: %v", serverInfo.Name, rerr)
		}
	}

	if a.ssoTracker != nil {
		reason := ""
		if err != nil {
			reason = err.Error()
		}
		switch {
		case isSSOFreshTokenRefused(err):
			a.ssoTracker.MarkSSOFreshTokenRefused(sub, serverInfo.Name, reason)
			if failure, ok := a.ssoTracker.activeFailure(sub, serverInfo.Name); ok {
				a.scheduleSSORetry(ctx, serverInfo.Name, musterIssuer, failure.backoff())
			}
		case isSSOTransportError(err):
			a.ssoTracker.MarkSSOTransportFailed(sub, serverInfo.Name, reason)
		default:
			a.ssoTracker.MarkSSOFailedWithReason(sub, serverInfo.Name, reason)
		}
	}

	// The session's cached capabilities for this server describe a
	// connection that no longer exists (a mark without a client is revoked
	// above once its reconnect failed). Left in place they keep the
	// server's tools in the session's listing -- and, through the family
	// routing index, in everyone's -- while every call fails (#1162).
	// Drop them; the next successful connection repopulates the cache
	// and notifies the person's sessions, as it does for a first login.
	a.dropSessionCapabilities(ctx, sessionID, sub, serverInfo.Name, "SSO connection failed")
	return ssoConnectFailed
}

// dropSessionCapabilities removes what the capability store holds for one
// session+server pair and tells the person's live transport sessions that the
// corresponding capability lists changed, so a client that has already listed
// re-lists. Nothing is sent when the store held no entry.
func (a *AggregatorServer) dropSessionCapabilities(ctx context.Context, sessionID, sub, serverName, reason string) {
	if a.capabilityStore == nil || sessionID == "" {
		return
	}
	cached, err := a.capabilityStore.Get(ctx, sessionID, serverName)
	if err != nil || cached == nil {
		return
	}
	if err := a.capabilityStore.DeleteEntry(ctx, sessionID, serverName); err != nil {
		logging.Warn("Aggregator", "Failed to drop cached capabilities for %s (session %s): %v",
			serverName, logging.TruncateIdentifier(sessionID), err)
		return
	}
	logging.Info("Aggregator", "Dropped cached capabilities for %s (session %s: %d tools, %d resources, %d prompts): %s",
		serverName, logging.TruncateIdentifier(sessionID), len(cached.Tools), len(cached.Resources), len(cached.Prompts), reason)
	a.notifySubjectMethods(sub, capabilityMethodsFor(len(cached.Tools) > 0, len(cached.Resources) > 0, len(cached.Prompts) > 0))
}
