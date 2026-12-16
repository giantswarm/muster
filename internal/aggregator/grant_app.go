package aggregator

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/giantswarm/muster/v5/internal/api"
	internalmcp "github.com/giantswarm/muster/v5/internal/mcpserver"
	oauthstore "github.com/giantswarm/muster/v5/internal/oauth/store"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// A server for an organization's principal that names a provider App in
// spec.auth.grantApp is reached by the people who see it too: each on a
// connection of their own (the session's pooled client, never another
// caller's and never the principal's), with Authorization: Bearer <the access
// token of their own grant of the App> on every request, the handshake
// included. The grant is read for each request from the person's subject
// grant of the App's issuer, which muster refreshes when it is due
// (api.FullTokenByIssuerForUser), so a connection outlives the access token
// it opened with. No Dex token of the person goes to the server.
//
// The grant goes only to a URL the App lists in its serverURLs
// (api.GrantAppRefusal), checked before any grant is read and again for every
// request's destination; the client stops on redirects
// (internalmcp.NewBearerHTTPClient) and its transport is the server's
// (api.ServerTransport), so the guard of organization destinations applies.
// A person without the grant is answered auth_required with the App's
// sign-in, and the server connects once they granted it.

// grantAppOf returns the provider App a person reaches the server with
// (spec.auth.grantApp), or "" when no person reaches it.
func grantAppOf(info *ServerInfo) string {
	if info == nil || !info.AuthConfig.ReachesPeopleWithGrant() {
		return ""
	}
	return info.AuthConfig.GrantApp
}

// reachedWithGrant reports whether the caller of ctx reaches the server with
// their own grant of its provider App: the server names one, and the caller
// is no organization principal.
func reachedWithGrant(ctx context.Context, info *ServerInfo) bool {
	if grantAppOf(info) == "" {
		return false
	}
	_, principal := api.OrganizationPrincipalFromContext(ctx)
	return !principal
}

// grantAppRefusal returns why muster may not reach the server with a person's
// grant of its App: the server is Failed, its principalAudience off the
// platform's list (principalAudienceRefusal), or its URL is not among the
// App's serverURLs. The same answer, in the same order, as the service's
// start gives.
func grantAppRefusal(info *ServerInfo) error {
	if err := principalAudienceRefusal(info); err != nil {
		return err
	}
	return api.GrantAppRefusal(grantAppOf(info), info.URL)
}

// appGrantToken returns the access token of the person's grant of the App
// named app, refreshed when due, or "" when they hold none.
func (a *AggregatorServer) appGrantToken(sessionID, sub, app string) string {
	config, ok := a.providerApps.get(app)
	if !ok {
		return ""
	}
	token := api.FullTokenByIssuerForUser(api.GetOAuthHandler(), sessionID, sub, config.Issuer)
	if token == nil {
		return ""
	}
	return token.AccessToken
}

// newGrantAppClient builds, uninitialized, the connection of the person of
// ctx to a server they reach with their grant of its App. The transport reads
// the grant for each request and sends nothing without it; a person who holds
// none gets a *sessionNotAuthenticatedError before anything is sent.
func (a *AggregatorServer) newGrantAppClient(ctx context.Context, info *ServerInfo) (*internalmcp.StreamableHTTPClient, error) {
	sessionID, sub, err := requireSessionContext(ctx, info.Name)
	if err != nil {
		return nil, err
	}
	if !reachedWithGrant(ctx, info) {
		return nil, fmt.Errorf("server %s is reached with a person's grant of its spec.auth.grantApp only", info.Name)
	}
	if view := api.CallerVisibility(ctx); !view.Sees(info.Name) {
		return nil, unseenError(view, fmt.Sprintf("server %s not found in registry", info.Name))
	}
	if err := grantAppRefusal(info); err != nil {
		return nil, err
	}
	app := grantAppOf(info)
	headers, err := sessionHeaders(ctx, info)
	if err != nil {
		return nil, err
	}
	tokenFor := func(_ context.Context, serverURL string) (string, error) {
		if err := api.GrantAppRefusal(app, serverURL); err != nil {
			return "", err
		}
		token := a.appGrantToken(sessionID, sub, app)
		if token == "" {
			return "", &sessionNotAuthenticatedError{server: info.Name}
		}
		return token, nil
	}
	// The first credential is resolved before the handshake: a person
	// without the grant is told to grant it, and nothing reaches the server.
	if _, err := tokenFor(ctx, info.URL); err != nil {
		return nil, err
	}
	return internalmcp.NewBearerHTTPClient(info.URL, headers, info.RequestMeta, api.ServerTransport(info.Name), tokenFor).
		WithTimeout(info.Timeout).
		WithMaxCallDuration(info.MaxCallDuration), nil
}

// EstablishConnectionWithAppGrant connects the person's session to a server
// they reach with their grant of its App, as EstablishConnectionAsPrincipal
// connects the principal's: it initializes the client, stores the server's
// tools, resources and prompts for the session and marks the session
// authenticated to the server. The caller pools the returned client.
func EstablishConnectionWithAppGrant(ctx context.Context, a *AggregatorServer, info *ServerInfo) (*ConnectionResult, error) {
	sessionID, sub, err := requireSessionContext(ctx, info.Name)
	if err != nil {
		return nil, err
	}
	if a.sessionConnectedHere(ctx, sessionID, info.Name) {
		return &ConnectionResult{ServerName: info.Name}, nil
	}
	client, err := a.newGrantAppClient(ctx, info)
	if err != nil {
		return nil, err
	}
	a.recordHandshakes(info.Name, client)
	if err := client.Initialize(ctx); err != nil {
		_ = client.Close()
		return nil, transportUnlessAuth(fmt.Errorf("connect with the grant of provider App %s: %w", grantAppOf(info), err))
	}
	tools, err := listConnectorTools(ctx, client)
	if err != nil {
		_ = client.Close()
		return nil, transportUnlessAuth(fmt.Errorf("list the tools with the grant of provider App %s: %w", grantAppOf(info), err))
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
	notifyMCPServerConnected(info.Name, "a person's grant of provider App "+grantAppOf(info))
	logging.InfoWithAttrs("Connection", "Session connected with the person's grant of a provider App",
		slog.String("server", info.Name),
		slog.String("app", grantAppOf(info)),
		slog.String("sessionID", logging.TruncateIdentifier(sessionID)),
		slog.String("sub", logging.TruncateIdentifier(sub)),
		slog.Int("tools", len(tools)))
	return &ConnectionResult{
		ServerName:    info.Name,
		ToolCount:     len(tools),
		ResourceCount: len(resources),
		PromptCount:   len(prompts),
		Client:        client,
	}, nil
}

// adoptAppGrant connects the session to a server the person reaches with
// their grant of its App, when they hold the grant and this replica holds no
// connection of the session's to it, and reports whether the session is
// connected afterwards. A person without the grant, a server they may not
// see, that is down or refused, is left unconnected with a nil error: the
// caller keeps its answer for it (the App's sign-in). A connect that failed
// for the person before is left to its backoff and answered with its reason.
func (a *AggregatorServer) adoptAppGrant(ctx context.Context, info *ServerInfo, sessionID, sub string) (bool, error) {
	if sessionID == "" || sub == "" || a.authStore == nil || !reachedWithGrant(ctx, info) {
		return false, nil
	}
	if info.IsDown() || grantAppRefusal(info) != nil {
		return false, nil
	}
	// The person's grant never reaches a server they may not see.
	if refuseUnseenServer(ctx, info.Name, "connect with the person's grant of a provider App") {
		return false, nil
	}
	if a.sessionConnectedHere(ctx, sessionID, info.Name) {
		return true, nil
	}
	app := grantAppOf(info)
	if a.appGrantToken(sessionID, sub, app) == "" {
		return false, nil
	}
	if a.ssoTracker != nil {
		if failure, failing := a.ssoTracker.activeFailure(sub, info.Name); failing {
			return false, appGrantConnectError(info, failure.reason)
		}
	}
	// Concurrent first calls of one session share one connect.
	ended := a.connects.begin(sessionServer{sessionID: sessionID, server: info.Name})
	defer ended()
	result, err, _ := a.subjectGrantGroup.Do(sessionID+"/"+info.Name, func() (any, error) {
		connectCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), subjectGrantConnectTimeout)
		defer cancel()
		connectCtx = api.WithSessionID(api.WithSubject(connectCtx, sub), sessionID)
		switch a.connectSSOServer(connectCtx, info, a.getMusterIssuer()) {
		case ssoConnected, ssoAlreadyConnected:
			return true, nil
		}
		reason := "the connect failed"
		if a.ssoTracker != nil {
			if failure, ok := a.ssoTracker.activeFailure(sub, info.Name); ok {
				reason = failure.reason
			}
		}
		return false, appGrantConnectError(info, reason)
	})
	if err != nil {
		return false, err
	}
	connected, _ := result.(bool)
	return connected, nil
}

// appGrantConnectError is the failure of connecting a person to a server with
// their grant of its App: the server refused the grant or could not be
// reached. A grant the provider no longer honours is replaced by granting the
// App again.
func appGrantConnectError(info *ServerInfo, reason string) error {
	app := grantAppOf(info)
	return fmt.Errorf("server %s could not be connected with your grant of provider App %s: %s. "+
		"If the provider no longer accepts the grant, run core_auth_logout app=%s, then core_auth_login app=%s",
		info.Name, app, reason, app, app)
}

// pooledHere reports whether this replica's pool holds the session's
// connection to the server.
func (a *AggregatorServer) pooledHere(sessionID, serverName string) bool {
	if a.connPool == nil {
		return false
	}
	_, pooled := a.connPool.Get(sessionID, serverName)
	return pooled
}

// grantAppServers returns the names of the registered servers people reach
// with their grant of the App named app.
func (a *AggregatorServer) grantAppServers(app string) []string {
	var names []string
	for name, info := range a.registry.GetAllServers() {
		if grantAppOf(info) == app {
			names = append(names, name)
		}
	}
	return names
}

// onProviderAppGranted runs once a person's grant of an App is filed: the
// failures their earlier connects to the servers reached with the App's grant
// recorded are cleared, and their sessions are told that their lists changed,
// so the next listing connects those servers with the new grant, without a
// restart.
func (a *AggregatorServer) onProviderAppGranted(sub, app string) {
	servers := a.grantAppServers(app)
	if len(servers) == 0 {
		return
	}
	if a.ssoTracker != nil {
		for _, name := range servers {
			a.ssoTracker.ClearSSOFailed(sub, name)
		}
	}
	a.notifySubjectListsChanged(sub)
}

// requireAppGrant answers whether the person's session may call a server they
// reach with their grant of its App: they hold the grant, and the session is
// connected to the server on this replica or connects now (adoptAppGrant).
// Without the grant the error is a *sessionNotAuthenticatedError, which the
// call answers with the App's sign-in; a connection the session still holds
// from before the grant was dropped is closed first.
func (a *AggregatorServer) requireAppGrant(ctx context.Context, info *ServerInfo, sessionID, sub string) error {
	if a.appGrantToken(sessionID, sub, grantAppOf(info)) == "" {
		if a.pooledHere(sessionID, info.Name) {
			a.disconnectSessionServer(ctx, sessionID, info.Name)
		}
		return &sessionNotAuthenticatedError{server: info.Name}
	}
	connected, err := a.adoptAppGrant(ctx, info, sessionID, sub)
	if err != nil {
		return err
	}
	if !connected {
		// The person holds the grant: what is missing is the server (down).
		return fmt.Errorf("server %s is unavailable, so this session holds no connection to it", info.Name)
	}
	return nil
}
