package aggregator

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/pkg/logging"
	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
)

// A person signs in to a server they reach with their grant of its provider
// App (spec.auth.grantApp) by granting the App: core_auth_login server=<name>
// answers the App's sign-in, as core_auth_login app=<App> does, or connects
// the session when the person holds the grant already. The sign-in is the
// App's: its URL elicitation and pending challenge are keyed by the App's
// flow ("app:<App>"), so its callback completes them, whichever server's call
// asked for it.

// appFlow is the OAuth flow name of the App's sign-in.
func appFlow(app string) string {
	return api.ProviderAppFlowPrefix + app
}

// challengeKey is the name a sign-in challenge of core_auth_login for
// serverName is recorded under: the App's flow when the answer is a provider
// App's sign-in (structuredContent.app), whose callback completes it, and the
// server otherwise.
func challengeKey(serverName string, result *api.CallToolResult) string {
	if result != nil {
		if structured, ok := result.StructuredContent.(map[string]any); ok {
			if app, _ := structured[providerAppArg].(string); app != "" {
				return appFlow(app)
			}
		}
	}
	return serverName
}

// appSignInAnswer is signInAnswer for a server the person reaches with their
// grant of its App: the App's sign-in, held as the session's pending challenge
// for the App, or connected when the person holds the grant and the session
// connected with it.
func (a *AggregatorServer) appSignInAnswer(ctx context.Context, serverName, app, sessionID, reason string) (*mcp.CallToolResult, bool, error) {
	flow := appFlow(app)
	login, err := a.pendingSignIns.answer(sessionID, flow, func() (*api.CallToolResult, error) {
		return NewAuthToolProvider(a).handleAuthLogin(api.WithExactMCPServerKeys(ctx), map[string]any{resourceServerArg: serverName})
	})
	if err != nil {
		return nil, false, fmt.Errorf("server %s requires a grant of provider App %s and the sign-in could not be started: %w", serverName, app, err)
	}
	if !login.IsError && loginConnected(login) {
		return nil, true, nil
	}
	if authURL := challengeURL(login); authURL != "" {
		recordSignInChallenge(ctx, signInChallenge{sessionID: sessionID, server: flow, authURL: authURL, reason: reason})
	}
	return authRequiredResult(serverName, reason, login), false, nil
}

// loginWithAppGrant is core_auth_login for a server the person reaches with
// their grant of its App: connected when the session is, a connect with the
// grant the person holds, or the App's sign-in (grantProviderApp, which
// charges limit). An explicit login retries a connect that failed before.
func (p *AuthToolProvider) loginWithAppGrant(ctx context.Context, sessionID, sub string, info *ServerInfo, limit attemptLimit) *api.CallToolResult {
	a := p.aggregator
	app := grantAppOf(info)
	if a.appGrantToken(sessionID, sub, app) == "" {
		return p.grantProviderApp(ctx, sessionID, sub, app, limit)
	}
	if a.sessionConnectedHere(ctx, sessionID, info.Name) {
		return &api.CallToolResult{
			Content:           []any{fmt.Sprintf("Server '%s' is %s with your grant of provider App '%s'.", info.Name, api.AuthMsgAlreadyAuthenticated, app)},
			StructuredContent: map[string]any{statusField: string(pkgoauth.SessionServerStatusConnected), providerAppArg: app},
		}
	}
	if a.ssoTracker != nil {
		a.ssoTracker.ClearSSOFailed(sub, info.Name)
	}
	connected, err := a.adoptAppGrant(ctx, info, sessionID, sub)
	if err != nil || !connected {
		if err == nil {
			err = fmt.Errorf("server %s is unavailable", info.Name)
		}
		recordLoginFailure(ctx, a.authMetrics, info.Name, sub, "app_grant_connect_failed")
		return &api.CallToolResult{Content: []any{err.Error()}, IsError: true}
	}
	if a.authMetrics != nil {
		a.authMetrics.RecordLoginSuccess(info.Name, sub)
	}
	logging.InfoWithAttrs("AuthTools", "Session connected with the person's grant of a provider App on login",
		slog.String("server", info.Name),
		slog.String("app", app),
		slog.String("sessionID", logging.TruncateIdentifier(sessionID)))
	return &api.CallToolResult{
		Content:           []any{fmt.Sprintf("%s to '%s' with your grant of provider App '%s'.", api.AuthMsgSuccessfullyConnected, info.Name, app)},
		StructuredContent: map[string]any{statusField: string(pkgoauth.SessionServerStatusConnected), providerAppArg: app},
	}
}

// appGrantStatus is the session's state on a server the person reaches with
// their grant of its App, and why it is not connected when a connect with the
// grant failed: connected, auth_required without the grant, reauth_required
// when the server refused it, unreachable when it could not be reached.
func (a *AggregatorServer) appGrantStatus(ctx context.Context, sub, sessionID string, info *ServerInfo) (pkgoauth.SessionServerStatus, string) {
	switch {
	case info.GetStatus() == api.StateUnreachable:
		return pkgoauth.SessionServerStatusUnreachable, ""
	case info.IsDown():
		return pkgoauth.SessionServerStatusDisconnected, ""
	}
	if a.authStore != nil {
		if authenticated, _ := a.authStore.IsAuthenticated(ctx, sessionID, info.Name); authenticated {
			return pkgoauth.SessionServerStatusConnected, ""
		}
	}
	if a.appGrantToken(sessionID, sub, grantAppOf(info)) == "" {
		return pkgoauth.SessionServerStatusAuthRequired, ""
	}
	if a.ssoTracker != nil {
		if failure, failing := a.ssoTracker.activeFailure(sub, info.Name); failing {
			if failure.kind == ssoFailureTransport {
				return pkgoauth.SessionServerStatusUnreachable, failure.reason
			}
			return pkgoauth.SessionServerStatusReauthRequired, failure.reason
		}
	}
	return pkgoauth.SessionServerStatusAuthRequired, ""
}

// awaitsAppGrantFor reports whether the person of ctx reaches the server with
// a grant of its App they do not hold: core_auth_login would answer the App's
// sign-in for it.
func (a *AggregatorServer) awaitsAppGrantFor(ctx context.Context, info *ServerInfo, sessionID string) bool {
	if !reachedWithGrant(ctx, info) || principalServerAccessRefusal(ctx, info) != nil {
		return false
	}
	return a.appGrantToken(sessionID, getUserSubjectFromContext(ctx), grantAppOf(info)) == ""
}
