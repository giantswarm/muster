package aggregator

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/giantswarm/muster/v5/internal/api"
	configPkg "github.com/giantswarm/muster/v5/internal/config"
	"github.com/giantswarm/muster/v5/internal/oauth"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// This file contains aggregator manager logic that coordinates between
// the aggregator server and event handling to provide automatic MCP
// server registration based on health status.

// AggregatorManager provides a high-level interface for managing the aggregator server
// and coordinating automatic MCP server registration based on service health status.
//
// The manager combines the aggregator server with event handling to provide:
//   - Automatic registration of healthy MCP servers
//   - Event-driven updates when service states change
//   - Periodic retry mechanisms for failed registrations
//   - Centralized lifecycle management
//   - OAuth proxy for remote MCP server authentication
//
// It acts as the primary entry point for the aggregator functionality and
// integrates with the muster service architecture through the central API pattern.
type AggregatorManager struct {
	mu     sync.RWMutex
	config AggregatorConfig

	// External dependencies - accessed through the central API pattern
	orchestratorAPI api.OrchestratorAPI
	serviceRegistry api.ServiceRegistryHandler

	// Internal components
	aggregatorServer *AggregatorServer // The core MCP server that exposes aggregated capabilities
	eventHandler     *EventHandler     // Handles service state change events
	oauthManager     *oauth.Manager    // OAuth proxy for remote MCP server authentication

	// definitionPins is the authorization server each MCPServer definition
	// was pinned with, see pinDefinedAuthorizationServers.
	definitionPinsMu sync.Mutex
	definitionPins   map[string]*api.MCPServerAuthAuthorizationServer

	// Lifecycle management
	ctx        context.Context    // Context for coordinating shutdown
	cancelFunc context.CancelFunc // Function to cancel the context
}

// NewAggregatorManager creates a new aggregator manager with the specified configuration.
//
// The manager requires access to the orchestrator API for receiving service state events
// and the service registry for querying service information. These dependencies are
// provided through the central API pattern to maintain loose coupling.
//
// Args:
//   - ctx: bounds the wait for a configured session store backend that is
//     not answering yet (see NewAggregatorServer)
//   - config: Configuration for the aggregator server behavior
//   - orchestratorAPI: Interface for receiving service lifecycle events
//   - serviceRegistry: Interface for querying service information
//
// Returns a configured but not yet started aggregator manager, or an error
// when the aggregator server cannot be created.
func NewAggregatorManager(ctx context.Context, config AggregatorConfig, orchestratorAPI api.OrchestratorAPI, serviceRegistry api.ServiceRegistryHandler, errorCallback func(err error)) (*AggregatorManager, error) {
	// Create the aggregator server with the provided configuration
	aggregatorServer, err := NewAggregatorServer(ctx, config, errorCallback)
	if err != nil {
		return nil, fmt.Errorf("failed to create aggregator server: %w", err)
	}

	manager := &AggregatorManager{
		config:           config,
		orchestratorAPI:  orchestratorAPI,
		serviceRegistry:  serviceRegistry,
		aggregatorServer: aggregatorServer,
		definitionPins:   make(map[string]*api.MCPServerAuthAuthorizationServer),
	}
	aggregatorServer.definedServers = manager.definedServers

	// Initialize OAuth manager if enabled (OAuth MCP client/proxy for authenticating TO remote MCP servers)
	if config.OAuth.Enabled {
		if err := config.OAuth.ValidateNamespaceCallback(); err != nil {
			return nil, err
		}
		if serverCfg, ok := config.OAuthServer.Config.(configPkg.OAuthServerConfig); ok && config.OAuthServer.Enabled {
			if err := configPkg.ValidateSignInCheckOrigin(config.OAuth.PublicURL, serverCfg.BaseURL); err != nil {
				return nil, err
			}
		}
		var oauthOpts []oauth.ManagerOption
		if source, ok := config.OAuthServer.Config.(configPkg.OAuthServerConfig); ok && config.OAuthServer.Enabled && (source.Provider == "dex" || source.Provider == "") {
			oauthOpts = append(oauthOpts, oauth.WithIDJAGProvider(source.Dex))
			if encryptor := createEncryptor(source); encryptor != nil {
				oauthOpts = append(oauthOpts, oauth.WithClientAssertionKeyEncryptor(encryptor))
			}
		}
		if vClient := manager.aggregatorServer.getValkeyClient(); vClient != nil {
			keyPrefix := manager.aggregatorServer.getValkeyKeyPrefix()
			enc := manager.aggregatorServer.getValkeyEncryptor()
			logging.Info("Aggregator-Manager", "Using Valkey-backed OAuth token, state, and client credential stores")
			oauthOpts = append(oauthOpts,
				oauth.WithValkeyTokenStore(oauth.NewValkeyTokenStore(vClient, oauth.DefaultTokenStoreTTL, keyPrefix, enc)),
				oauth.WithValkeyStateStore(oauth.NewValkeyStateStore(vClient, keyPrefix, enc)),
				oauth.WithValkeyClientCredentialStore(oauth.NewValkeyClientCredentialStore(vClient, keyPrefix, enc)),
			)
		}

		manager.oauthManager = oauth.NewManager(config.OAuth, oauthOpts...)

		if manager.oauthManager != nil {
			// Register OAuth handler with the API layer
			oauthAdapter := oauth.NewAdapter(manager.oauthManager)
			oauthAdapter.Register()
			logging.Info("Aggregator-Manager", "OAuth proxy enabled with public URL: %s", config.OAuth.PublicURL)

			// Register the auth completion callback to establish session connections
			// after browser OAuth completes
			manager.oauthManager.SetAuthCompletionCallback(manager.handleAuthCompletion)
		}
	}

	return manager, nil
}

// Start initializes and starts the aggregator manager.
//
// This method performs the following initialization sequence:
//  1. Starts the underlying aggregator server
//  2. Validates that required APIs are available
//  3. Performs initial sync of healthy MCP servers
//  4. Sets up event handling for automatic updates
//  5. Starts periodic retry mechanism for failed registrations
//
// The method is idempotent - calling it multiple times has no additional effect.
// Returns an error if any component fails to start.
func (am *AggregatorManager) Start(ctx context.Context) error {

	// Validate that required APIs are available
	if am.orchestratorAPI == nil {
		return fmt.Errorf("required APIs not available")
	}

	am.mu.Lock()
	defer am.mu.Unlock()

	// Create cancellable context for coordinating shutdown
	am.ctx, am.cancelFunc = context.WithCancel(ctx)

	// Start the aggregator server first
	if err := am.aggregatorServer.Start(am.ctx); err != nil {
		return fmt.Errorf("failed to start aggregator server: %w", err)
	}

	// Perform initial synchronization: Register all healthy running MCP servers
	if err := am.registerHealthyMCPServers(am.ctx); err != nil {
		logging.Warn("Aggregator-Manager", "Error during initial MCP server registration: %v", err)
		// Continue anyway - the event handler will handle future registrations
	}
	am.pinDefinedAuthorizationServers(am.ctx)

	// Create event handler with callbacks for registration/deregistration
	am.eventHandler = NewEventHandler(
		am.orchestratorAPI,
		am.registerSingleServer,
		am.deregisterOnStateChange,
		am.isServerAuthRequired,
		am.isServerSSOBased,
	)
	am.eventHandler.onServiceEvent = func(string) { am.pinDefinedAuthorizationServers(am.ctx) }

	// Start the event handler for automatic updates
	if err := am.eventHandler.Start(am.ctx); err != nil {
		// Stop the aggregator server if event handler fails
		_ = am.aggregatorServer.Stop(am.ctx)
		return fmt.Errorf("failed to start event handler: %w", err)
	}

	// Start periodic retry mechanism for failed registrations
	go am.retryFailedRegistrations(am.ctx)

	logging.Info("Aggregator-Manager", "Started aggregator manager on %s", am.aggregatorServer.GetEndpoint())
	return nil
}

// Stop gracefully shuts down the aggregator manager.
//
// This method stops all components in reverse order of startup:
//  1. Cancels the context to signal shutdown to all goroutines
//  2. Stops the event handler
//  3. Stops the OAuth manager
//  4. Stops the aggregator server
//  5. Waits for all background operations to complete
//
// The method is idempotent and can be called multiple times safely.
func (am *AggregatorManager) Stop(ctx context.Context) error {
	am.mu.Lock()
	defer am.mu.Unlock()

	// Cancel context to signal shutdown to all components
	if am.cancelFunc != nil {
		am.cancelFunc()
	}

	// Stop event handler first to prevent new registrations
	if am.eventHandler != nil {
		if err := am.eventHandler.Stop(); err != nil {
			logging.Error("Aggregator-Manager", err, "Error stopping event handler")
		}
	}

	// Stop OAuth manager
	if am.oauthManager != nil {
		am.oauthManager.Stop()
	}

	// Stop aggregator server and wait for graceful shutdown
	if am.aggregatorServer != nil {
		if err := am.aggregatorServer.Stop(ctx); err != nil {
			logging.Error("Aggregator-Manager", err, "Error stopping aggregator server")
		}
	}

	logging.Info("Aggregator-Manager", "Stopped aggregator manager")
	return nil
}

// GetServiceData returns comprehensive service monitoring data.
//
// This method provides detailed information about the aggregator's current state,
// including configuration, connection status, tool/resource/prompt counts,
// and server statistics. The data is suitable for monitoring dashboards
// and health checks.
//
// Returns a map containing various metrics and status information.
func (am *AggregatorManager) GetServiceData() map[string]interface{} {
	am.mu.RLock()
	defer am.mu.RUnlock()

	data := map[string]interface{}{
		"port": am.config.Port,
		"host": am.config.Host,
	}

	// Add aggregator server metrics if available
	if am.aggregatorServer != nil {
		data["endpoint"] = am.aggregatorServer.GetEndpoint()

		// Get capability counts
		tools := am.aggregatorServer.GetTools()
		resources := am.aggregatorServer.GetResources()
		prompts := am.aggregatorServer.GetPrompts()

		data["tools"] = len(tools)
		data["resources"] = len(resources)
		data["prompts"] = len(prompts)

		// Calculate server connectivity statistics
		totalServers := 0
		connectedServers := 0

		if am.serviceRegistry != nil {
			// Get all MCP services from the registry
			allServices := am.serviceRegistry.GetByType(api.TypeMCPServer)
			totalServers = len(allServices)

			// Count healthy running/connected services (these have ready clients)
			for _, service := range allServices {
				if api.IsActiveState(service.GetState()) && service.GetHealth() == api.HealthHealthy {
					connectedServers++
				}
			}
		}

		data["servers_total"] = totalServers
		data["servers_connected"] = connectedServers
	}

	// Add event handler status
	if am.eventHandler != nil {
		data["event_handler_running"] = am.eventHandler.IsRunning()
	}

	return data
}

// registerHealthyMCPServers performs initial synchronization by registering all
// currently healthy and running MCP servers.
//
// This method is called during startup to ensure that existing healthy servers
// are immediately available through the aggregator. It only registers servers
// that are both running and healthy, as this guarantees that their MCP clients
// are ready for use.
//
// Returns an error if the service registry is unavailable, but continues
// processing even if individual server registrations fail.
func (am *AggregatorManager) registerHealthyMCPServers(ctx context.Context) error {
	if am.serviceRegistry == nil {
		return fmt.Errorf("service registry not available")
	}

	// Get all MCP services from the registry
	mcpServices := am.serviceRegistry.GetByType(api.TypeMCPServer)

	registeredCount := 0
	for _, service := range mcpServices {
		// Only register servers that are running/connected AND healthy (client is guaranteed ready)
		if !api.IsActiveState(service.GetState()) || service.GetHealth() != api.HealthHealthy {
			continue
		}

		// Session-auth servers get their pending-auth entry from the service's
		// auth-required hook (or the periodic heal), never a shared client.
		if serviceUsesSessionAuth(service) {
			logging.Debug("Aggregator-Manager", "Skipping global registration of %s - server uses session-level auth", service.GetName())
			continue
		}

		// Attempt to register the healthy server
		if err := am.registerSingleServer(ctx, service.GetName()); err != nil {
			logging.Warn("Aggregator-Manager", "Failed to register healthy MCP server %s: %v",
				service.GetName(), err)
			// Continue with other servers
		} else {
			registeredCount++
		}
	}

	if registeredCount > 0 {
		logging.Info("Aggregator-Manager", "Initial sync completed: registered %d healthy MCP servers", registeredCount)
	}

	return nil
}

// registerSingleServer registers a single MCP server with the aggregator.
//
// This method is called when a server becomes healthy and running. Since the
// service architecture guarantees that running+healthy services have ready
// MCP clients, this method can safely extract and use the client immediately.
//
// If the server returns a 401 during initialization, the method will register
// the server in auth_required state with a synthetic authentication tool.
//
// Args:
//   - ctx: Context for the registration operation
//   - serverName: Unique name of the server to register
//
// Returns an error if the server cannot be found, has no client, or
// registration with the aggregator fails.
func (am *AggregatorManager) registerSingleServer(ctx context.Context, serverName string) error {
	// Get the service from registry
	service, exists := am.serviceRegistry.Get(serverName)
	if !exists {
		return fmt.Errorf("service %s not found", serverName)
	}

	// Get service data - this contains the MCP client and configuration
	serviceData := service.GetServiceData()
	if serviceData == nil {
		return fmt.Errorf("no service data available for %s", serverName)
	}

	// Last line of defense for issue #1135: whatever state the service is in,
	// a server configured for session-level auth must never be reachable
	// through one shared client. Its client — if the service kept one — carries
	// no user token and would fail with 401 for every caller.
	if authConfig, _ := serviceData["auth"].(*api.MCPServerAuth); authConfig.UsesSessionAuth() {
		return fmt.Errorf("server %s is configured for session-level auth (forwardToken or tokenExchange) and is connected per session, not globally", serverName)
	}

	toolPrefix, _ := serviceData["toolPrefix"].(string)
	family, _ := serviceData["family"].(*api.MCPServerFamily)
	namespace, _ := serviceData["namespace"].(string)
	uid, _ := serviceData[api.ServiceDataUID].(string)
	createdAt, _ := serviceData[api.ServiceDataCreatedAt].(time.Time)
	timeout, _ := serviceData["timeout"].(time.Duration)
	maxCallDuration, _ := serviceData["maxCallDuration"].(time.Duration)

	clientInterface, exists := serviceData["client"]
	if !exists || clientInterface == nil {
		return fmt.Errorf("no MCP client available for %s (service state inconsistent)", serverName)
	}

	mcpClient, ok := clientInterface.(MCPClient)
	if !ok {
		return fmt.Errorf("invalid MCP client type for %s", serverName)
	}

	if err := am.retirePendingAuth(ctx, serverName); err != nil {
		return fmt.Errorf("failed to retire the pending sign-in of %s: %w", serverName, err)
	}

	registration := ServerRegistration{
		Name:            serverName,
		Namespace:       namespace,
		UID:             uid,
		CreatedAt:       createdAt,
		ToolPrefix:      toolPrefix,
		Family:          family,
		Timeout:         timeout,
		MaxCallDuration: maxCallDuration,
	}
	if err := am.aggregatorServer.RegisterServer(ctx, registration, mcpClient); err != nil {
		return fmt.Errorf("failed to register server: %w", err)
	}

	familyName := ""
	if family != nil {
		familyName = family.Name
	}
	logging.Info("Aggregator-Manager", "Successfully registered MCP server %s (prefix=%q family=%q)", serverName, toolPrefix, familyName)
	return nil
}

// RegisterServerPendingAuth registers a server that requires OAuth authentication
// before its tools can be exposed. Per ADR-008, no synthetic auth tools are
// created; users authenticate via core_auth_login.
//
// AuthConfig inside registration may be nil; in either case the server is
// flagged as requiring per-session authentication.
func (am *AggregatorManager) RegisterServerPendingAuth(registration PendingAuthRegistration) error {
	// A tenant server is adopted before the lock: the first adoption in a
	// namespace may sweep the stores, and other registrations need not wait
	// for it. The entry is written only after it.
	issuerFromMemory := false
	if aggregatorServer := am.GetAggregatorServer(); aggregatorServer != nil {
		// A server that discovers a subject-scoped issuer keeps the issuer
		// muster learned for it at the same URL when the 401 names none, so a
		// re-registration does not release its pin; the issuer is looked up
		// again in the background, in case the backend moved.
		registration, issuerFromMemory = aggregatorServer.withRememberedIssuer(registration)
		adoptCtx, cancelAdopt := context.WithTimeout(context.Background(), tenantForgetTimeout)
		err := aggregatorServer.adoptTenantServer(adoptCtx, registration.ServerRegistration, pendingIssuerKeys(registration), tenantDestination(registration.URL, registration.AuthConfig))
		cancelAdopt()
		if err != nil {
			return err
		}
	}

	am.mu.Lock()
	defer am.mu.Unlock()

	if am.aggregatorServer == nil {
		return fmt.Errorf("aggregator server not available")
	}

	// The auth config the registry held for the server until now: a changed
	// or removed authorization-server description is released below, before
	// the new one is applied.
	var previousURL string
	var previousAuth *api.MCPServerAuth
	var previousDescription *api.MCPServerAuthAuthorizationServer
	var previousHeaders map[string]string
	var previousHeadersFrom []api.MCPServerHeaderFrom
	previouslyRegistered := false
	if previous, ok := am.aggregatorServer.GetRegistry().GetServerInfo(registration.Name); ok {
		previousURL = previous.URL
		previousAuth = previous.AuthConfig
		previousDescription = serverDescription(previous)
		previousHeaders = previous.Headers
		previousHeadersFrom = previous.HeadersFrom
		previouslyRegistered = true
	}

	if err := am.aggregatorServer.GetRegistry().RegisterPendingAuth(registration); err != nil {
		return err
	}
	am.aggregatorServer.reconnects.settled(registration.Name)

	// Hand an operator-described authorization server (pre-registered client,
	// pinned endpoints, subject-scoped grants) -- or the discovered issuer of
	// a server with subject-scoped grants -- to the OAuth handler now, so the
	// very first session finds an existing subject grant without a login
	// round trip. Logins retry the pin, so a failure here only delays.
	if info, ok := am.aggregatorServer.GetRegistry().GetServerInfo(registration.Name); ok {
		pinCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		am.aggregatorServer.releaseAuthorizationServerDescription(pinCtx, registration.Name, previousDescription)
		if err := am.aggregatorServer.pinAuthorizationServer(pinCtx, info); err != nil {
			logPinDeferred(info, err)
		}
		cancel()
		// Learned in the background when neither the 401 nor an earlier
		// lookup named it, and checked again when it came from memory; the
		// registration does not wait.
		am.aggregatorServer.lookupDiscoveredIssuer(registration.Name, issuerFromMemory)
	}

	// A changed auth configuration (forwardToken replaced by a pinned
	// authorization server, another issuer or client Secret, a changed token
	// exchange) invalidates the connections live sessions made under the
	// previous one: they are put back to auth_required for the server, so
	// the sessions' next call answers with the sign-in instead of the
	// backend's 401 and core_auth_login is not refused as "already
	// authenticated" (#1276). A first registration and a re-registration on
	// an unchanged configuration (a restart, a retry) leave the sessions be.
	if invalidated, changed := sessionAuthInvalidated(previousAuth, registration.AuthConfig); invalidated {
		am.aggregatorServer.resetSessionAuth(context.Background(), registration.Name, changed)
	} else if previouslyRegistered && registration.AuthConfig.ServesOrganizationPrincipal() && previousURL != registration.URL {
		am.aggregatorServer.resetSessionAuth(context.Background(), registration.Name, "url")
	} else if previouslyRegistered && (!maps.Equal(previousHeaders, registration.Headers) || !slices.Equal(previousHeadersFrom, registration.HeadersFrom)) {
		// The connections live sessions hold were opened with the previous
		// spec.headers, and a server that reads them at the handshake (a
		// toolset selector) answered them accordingly: they go the same way,
		// so the sessions' next connection carries the new set (#1304).
		am.aggregatorServer.resetSessionAuth(context.Background(), registration.Name, "headers")
	}

	// The connections live sessions keep run under the budget the server
	// had when each was opened: a changed spec.timeout or
	// spec.progress.maxDuration reaches their next call here, not only the
	// connections opened after it.
	if pool := am.aggregatorServer.connPool; pool != nil {
		if n := pool.SetServerBudget(registration.Name, registration.Timeout, registration.MaxCallDuration); n > 0 {
			logging.Debug("Aggregator", "Applied timeout=%s maxCallDuration=%s of %s to %d live session connection(s)",
				registration.Timeout, registration.MaxCallDuration, registration.Name, n)
		}
	}

	// Wire pool notification callback for servers with session-scoped auth so that
	// OnNotification is auto-wired on every pooled client.
	if registration.AuthConfig.UsesSessionAuth() {
		am.aggregatorServer.wirePoolNotificationCallback(registration.Name)
	}

	return nil
}

// InvalidateServerAuth retires an entry that still uses the previous auth
// configuration until the service reconnects with the replacement.
func (am *AggregatorManager) InvalidateServerAuth(name string, auth *api.MCPServerAuth) error {
	am.mu.Lock()
	defer am.mu.Unlock()

	server := am.aggregatorServer
	if server == nil {
		return nil
	}
	info, registered := server.registry.GetServerInfo(name)
	if !registered {
		return nil
	}
	previous := authOrEmpty(info.AuthConfig)
	current := authOrEmpty(auth)
	invalidated, changed := sessionAuthInvalidated(previous, current)
	if !invalidated && previous.Type != current.Type {
		invalidated, changed = true, "type"
	}
	if !invalidated {
		return nil
	}
	server.reconnects.lost(name)
	if err := server.registry.Deregister(name); err != nil {
		server.reconnects.settled(name)
		return err
	}
	server.resetSessionAuth(context.Background(), name, changed)
	server.discovered.forget(name)
	releaseCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	server.releaseAuthorizationServerDescription(releaseCtx, name, serverDescription(info))
	return nil
}

// isServerAuthRequired checks if a server is currently in auth_required state.
// This is used by the event handler to avoid deregistering servers that are
// waiting for OAuth authentication.
func (am *AggregatorManager) isServerAuthRequired(serverName string) bool {
	am.mu.RLock()
	defer am.mu.RUnlock()

	if am.aggregatorServer == nil {
		return false
	}

	info, exists := am.aggregatorServer.GetRegistry().GetServerInfo(serverName)
	if !exists {
		return false
	}

	return info.RequiresSessionAuth() && !am.signInRefused(serverName) && !am.holdsOwnClient(serverName)
}

// holdsOwnClient reports whether the server's service holds a connection of
// its own. A Connected state alone does not say so: a session's sign-in is
// synced to the service too (issue #1211). A service that serves its sessions
// only never keeps a client.
func (am *AggregatorManager) holdsOwnClient(serverName string) bool {
	if am.serviceRegistry == nil {
		return false
	}
	service, exists := am.serviceRegistry.Get(serverName)
	return exists && service != nil && service.GetServiceData()["client"] != nil
}

// retirePendingAuth removes the pending-auth entry of a server whose service
// connected on its own after all: a refused key was replaced, or the backend
// stopped asking for a sign-in. Stored grants stay.
func (am *AggregatorManager) retirePendingAuth(ctx context.Context, serverName string) error {
	registry := am.aggregatorServer.GetRegistry()
	info, exists := registry.GetServerInfo(serverName)
	if !exists || !info.RequiresSessionAuth() {
		return nil
	}
	if err := registry.Deregister(serverName); err != nil {
		return err
	}
	am.aggregatorServer.resetSessionAuth(ctx, serverName, "connection")
	if store := am.aggregatorServer.capabilityStore; store != nil {
		if err := store.DeleteServer(ctx, serverName); err != nil {
			logging.Warn("Aggregator-Manager", "Failed to delete the session capabilities of %s: %v", serverName, err)
		}
	}
	am.aggregatorServer.discovered.forget(serverName)
	am.aggregatorServer.releaseAuthorizationServerDescription(ctx, serverName, serverDescription(info))
	return nil
}

// isServerSSOBased checks if a server is configured for session-level auth (token forwarding
// or token exchange). These servers are handled per-session rather than globally,
// so the event handler should skip global registration attempts for them.
//
// The answer comes from the server's own configuration — the MCPServer
// definition the service currently runs with — and only falls back to the
// aggregator registry entry for servers that have no service (registered
// directly). The registry entry is not a safe primary source: it only exists
// once the server has been registered, and on a configuration change the
// reconciler deregisters before it restarts. Reading the registry there found
// nothing, answered false, and let a server that had just gained
// auth.forwardToken be registered globally with a token-less client because
// the connection probe had reached a backend that still accepted anonymous
// requests (issue #1135).
//
// This method is called by the event handler when a server becomes healthy/connected
// to determine if global registration should be skipped.
//
// See Issue #318 for details on this design decision.
func (am *AggregatorManager) isServerSSOBased(serverName string) bool {
	if am.serviceRegistry != nil {
		if service, exists := am.serviceRegistry.Get(serverName); exists && service != nil {
			return serviceUsesSessionAuth(service)
		}
	}

	am.mu.RLock()
	defer am.mu.RUnlock()

	if am.aggregatorServer == nil {
		return false
	}

	info, exists := am.aggregatorServer.GetRegistry().GetServerInfo(serverName)
	if !exists {
		return false
	}

	return info.AuthConfig.UsesSessionAuth()
}

// serviceUsesSessionAuth reads the session-auth decision from a service's own
// definition (the "auth" entry of its service data), which is what the
// reconciler applies on a configuration change.
func serviceUsesSessionAuth(service api.ServiceInfo) bool {
	return serviceAuth(service).UsesSessionAuth()
}

// serviceServesOrganizationPrincipal reports whether service is an MCPServer
// for its namespace's organization principal (spec.auth.principalAudience).
// Its registration is no pending sign-in: RegisterPendingAuth logs it as what
// it is.
func serviceServesOrganizationPrincipal(service api.ServiceInfo) bool {
	return serviceAuth(service).ServesOrganizationPrincipal()
}

// serviceAuth is the auth configuration in service's data, nil without one.
func serviceAuth(service api.ServiceInfo) *api.MCPServerAuth {
	serviceData := service.GetServiceData()
	if serviceData == nil {
		return nil
	}
	authConfig, _ := serviceData["auth"].(*api.MCPServerAuth)
	return authConfig
}

// handleAuthCompletion is called after successful OAuth browser authentication.
// It establishes the connection to the MCP server using the new token.
//
// This callback is registered with the OAuth manager and called from the OAuth
// callback handler after a user successfully authenticates in the browser.
func (am *AggregatorManager) handleAuthCompletion(ctx context.Context, sessionID, userID, serverName, accessToken string) error {
	am.mu.RLock()
	aggregatorServer := am.aggregatorServer
	am.mu.RUnlock()

	if aggregatorServer == nil {
		return fmt.Errorf("aggregator server not available")
	}

	// The session's challenge is used up: a later auth_required answer
	// issues a new one.
	aggregatorServer.pendingSignIns.forget(sessionID, serverName)
	// The browser part is over whatever the connection's outcome: the client
	// retries and is answered with the call's result, its refusal, or a new
	// challenge.
	defer aggregatorServer.completeSignInElicitations(sessionID, serverName)

	// A provider App's grant is stored already: the servers that receive it
	// in a header read it on their next request, and the person's sessions
	// connect the servers they reach with it (spec.auth.grantApp) on their
	// next listing or call, which the list_changed sent here prompts.
	if app, ok := providerAppOfFlow(serverName); ok {
		logging.InfoWithAttrs("Aggregator-Manager", "provider_app_granted",
			slog.String("app", app),
			slog.String("subject", logging.TruncateIdentifier(userID)))
		aggregatorServer.onProviderAppGranted(userID, app)
		return nil
	}

	serverInfo, exists := aggregatorServer.GetRegistry().GetServerInfo(serverName)
	if !exists {
		return fmt.Errorf("server %s not found", serverName)
	}

	// The server may have been deactivated between the challenge and this
	// callback. The token is stored already (the OAuth handler does that
	// before calling here), so the sign-in is not lost: the first
	// core_auth_login after core_service_start finds it and connects without
	// a browser. Connecting now would flip the service state to connected,
	// make the event handler attempt a global registration that fails on the
	// stopped service ("service state inconsistent"), and hand the reconciler
	// a service to stop again (issue #1211).
	suspended, err := serverSuspended(ctx, serverName)
	if err != nil {
		return fmt.Errorf("cannot tell whether server %s is suspended: %w", serverName, err)
	}
	if suspended {
		logging.Warn("Aggregator-Manager", "OAuth callback for suspended server %s (spec.suspended=true): token stored for session=%s, no connection until core_service_start",
			serverName, logging.TruncateIdentifier(sessionID))
		return nil
	}

	var issuer, scope string
	if authInfo := serverInfo.GetAuthInfo(); authInfo != nil {
		issuer = api.ServerIssuerKey(serverName, authInfo.Issuer)
		scope = authInfo.Scope
	}

	logging.Info("Aggregator-Manager", "OAuth callback completing - establishing connection for session=%s server=%s",
		logging.TruncateIdentifier(sessionID), serverName)

	// Inject session ID and subject into the context for establishConnection
	ctx = api.WithSessionID(ctx, sessionID)
	ctx = api.WithSubject(ctx, userID)

	result, err := aggregatorServer.tryConnectWithToken(ctx, serverName, serverInfo.URL, issuer, scope, accessToken)
	if err != nil {
		return fmt.Errorf("failed to establish connection: %w", err)
	}

	if result != nil && len(result.Content) > 0 {
		logging.Debug("Aggregator-Manager", "Connection established successfully")
	}

	return nil
}

// deregisterSingleServer removes a single MCP server from the aggregator.
//
// This method is called when a server is no longer healthy or running.
// It cleanly removes the server from the aggregator, which will also
// remove all tools, resources, and prompts provided by that server.
//
// Args:
//   - serverName: Unique name of the server to deregister
//
// Returns an error if deregistration fails.
func (am *AggregatorManager) deregisterSingleServer(serverName string) error {
	// Deregister from the aggregator
	if err := am.aggregatorServer.DeregisterServer(serverName); err != nil {
		return fmt.Errorf("failed to deregister server: %w", err)
	}

	logging.Info("Aggregator-Manager", "Successfully deregistered MCP server %s", serverName)
	return nil
}

// deregisterOnStateChange is the event handler's deregistration callback. Unlike
// deregisterSingleServer (used when a service is gone) it keeps a pending-auth
// entry: the handler's own auth_required check and the removal are two steps,
// and the auth-required hook can register the entry in between while a stale
// state=starting event is being processed (the "Server not found" answer from
// core_auth_login right after startup). The registry decides under its lock.
func (am *AggregatorManager) deregisterOnStateChange(serverName string) error {
	if am.signInRefused(serverName) {
		// Removed with its pin, pending-auth entry or not (signInRefused).
		if err := am.aggregatorServer.DeregisterRefusedServer(serverName); err != nil {
			return fmt.Errorf("failed to deregister server: %w", err)
		}
		logging.Info("Aggregator-Manager", "Deregistered MCP server %s: muster refuses its sign-in", serverName)
		return nil
	}
	removed, err := am.aggregatorServer.DeregisterServerOnStateChange(serverName, am.serviceReconnecting(serverName))
	if err != nil {
		return fmt.Errorf("failed to deregister server: %w", err)
	}
	if !removed {
		logging.Debug("Aggregator-Manager", "Kept registration of %s - the entry requires per-session authentication", serverName)
		return nil
	}

	logging.Info("Aggregator-Manager", "Successfully deregistered MCP server %s", serverName)
	return nil
}

// serviceReconnecting reports whether a server whose entry the state-change
// handler removes is still alive and re-establishing its connection: its
// service exists and was not stopped. A Failed server with failed health
// probes has a reconnect due, and a Starting one is that reconnect; a
// stopped, stopping or deleted one is gone until someone starts it.
func (am *AggregatorManager) serviceReconnecting(serverName string) bool {
	if am.serviceRegistry == nil {
		return false
	}
	service, exists := am.serviceRegistry.Get(serverName)
	if !exists || service == nil {
		return false
	}
	switch service.GetState() {
	case api.StateStopped, api.StateStopping:
		return false
	}
	return true
}

// GetEndpoint returns the aggregator's MCP endpoint URL.
//
// The endpoint format depends on the configured transport:
//   - SSE: http://host:port/sse
//   - Streamable HTTP: http://host:port/mcp
//   - Stdio: "stdio"
//
// Returns an empty string if the aggregator server is not available.
func (am *AggregatorManager) GetEndpoint() string {
	am.mu.RLock()
	defer am.mu.RUnlock()

	if am.aggregatorServer != nil {
		return am.aggregatorServer.GetEndpoint()
	}

	return ""
}

// GetAggregatorServer returns the underlying aggregator server instance.
//
// This method provides access to advanced aggregator operations that are
// not exposed through the manager interface. It should be used carefully
// and primarily for testing or debugging purposes.
//
// Returns nil if the server is not initialized.
func (am *AggregatorManager) GetAggregatorServer() *AggregatorServer {
	am.mu.RLock()
	defer am.mu.RUnlock()
	return am.aggregatorServer
}

// GetEventHandler returns the event handler instance.
//
// This method is primarily intended for testing and debugging purposes
// to inspect the state of the event handling system.
//
// Returns nil if the event handler is not initialized.
func (am *AggregatorManager) GetEventHandler() *EventHandler {
	am.mu.RLock()
	defer am.mu.RUnlock()
	return am.eventHandler
}

// ManualRefresh manually triggers a re-synchronization of all healthy MCP servers.
//
// This method can be useful for debugging or when you need to force a refresh
// of the server registrations outside of the normal event-driven flow.
// It performs the same operation as the initial sync during startup.
//
// Args:
//   - ctx: Context for the refresh operation
//
// Returns an error if the refresh operation fails.
func (am *AggregatorManager) ManualRefresh(ctx context.Context) error {
	return am.registerHealthyMCPServers(ctx)
}

// retryFailedRegistrations runs a periodic background task that reconciles the
// aggregator registry against the service registry in both directions: it
// registers services that are healthy but not yet registered, and drops
// registrations whose service no longer exists.
//
// This mechanism provides resilience against temporary failures during
// initial registration or when services recover from unhealthy states.
// It runs until the provided context is cancelled.
//
// Args:
//   - ctx: Context for controlling the retry loop lifecycle
func (am *AggregatorManager) retryFailedRegistrations(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			am.pinDefinedAuthorizationServers(ctx)
			am.attemptPendingRegistrations(ctx)
			am.pruneOrphanedRegistrations()
		}
	}
}

// pruneOrphanedRegistrations deregisters aggregator entries whose MCPServer
// service no longer exists in the service registry.
//
// Deregistration is otherwise driven purely by service state-change events, and
// the event handler deliberately skips servers in auth_required state so a
// server waiting for OAuth keeps its pending-auth entry (see
// EventHandler.processEvent). Deleting such a server produces exactly that
// event: RemoveService stops the service — publishing a state change the
// handler declines to act on — and then unregisters it, leaving the aggregator
// entry behind with nothing left to ever remove it. The server then lingers in
// list_tools' servers_requiring_auth and auth://status, prompting sign-ins for
// a definition that no longer exists, until muster restarts (issue #1093).
//
// Both registration paths require a live service (registerSingleServer reads
// the service's MCP client; the pending-auth registration is driven by the
// service's own auth-required hook), so a registry entry without a service is
// always stale. Reconciling on the tick rather than at delete time also heals
// entries orphaned by a missed event or by an earlier muster version.
func (am *AggregatorManager) pruneOrphanedRegistrations() {
	if am.serviceRegistry == nil || am.aggregatorServer == nil {
		return
	}

	for name := range am.aggregatorServer.GetRegistry().GetAllServers() {
		if _, exists := am.serviceRegistry.Get(name); exists {
			continue
		}

		logging.Info("Aggregator-Manager", "Deregistering %s - no service exists for this registration", name)
		if err := am.deregisterSingleServer(name); err != nil {
			logging.Debug("Aggregator-Manager", "Failed to deregister orphaned server %s: %v", name, err)
		}
	}
}

// attemptPendingRegistrations tries to register services that are healthy
// but not yet registered with the aggregator.
//
// This method scans all MCP services and attempts to register any that are
// running and healthy but not currently registered. It's used by the retry
// mechanism to handle temporary registration failures.
//
// Args:
//   - ctx: Context for the registration attempts
func (am *AggregatorManager) attemptPendingRegistrations(ctx context.Context) {
	if am.serviceRegistry == nil {
		return
	}

	// Get all MCP services from the registry
	mcpServices := am.serviceRegistry.GetByType(api.TypeMCPServer)

	for _, service := range mcpServices {
		// A service in auth-required state must have a pending-auth registry
		// entry, or core_auth_login answers "Server not found". The entry is
		// normally created by the orchestrator's auth-required hook, but that
		// registration can be lost — e.g. the hook fired before this manager
		// existed (startup race, issue #1110). Heal the missing entry from the
		// service's own definition; AuthInfo is left empty and is re-discovered
		// on the next core_auth_login via the RFC 9728 probe -- except for a
		// server that discovers a subject-scoped issuer, which gets the issuer
		// remembered for it (withRememberedIssuer) and a background lookup.
		//
		// A server configured for session-level auth (forwardToken or
		// tokenExchange) takes the same path whatever state it reports: it is
		// connected per session, so the only registry entry it may ever have
		// is a pending-auth one (issue #1135).
		if service.GetState() == api.StateAuthRequired || serviceUsesSessionAuth(service) {
			if am.aggregatorServer != nil {
				if _, exists := am.aggregatorServer.GetRegistry().GetServerInfo(service.GetName()); exists {
					continue // Already registered
				}
			}
			if err := am.registerPendingAuthFromService(service); err != nil {
				logging.Debug("Aggregator-Manager", "Pending-auth heal failed for %s: %v", service.GetName(), err)
			} else if !serviceServesOrganizationPrincipal(service) {
				logging.Info("Aggregator-Manager", "Healed missing pending-auth registration for %s", service.GetName())
			}
			continue
		}

		// Only try services that are running/connected and healthy
		if !api.IsActiveState(service.GetState()) || service.GetHealth() != api.HealthHealthy {
			continue
		}

		// Check if already registered with aggregator
		if am.aggregatorServer != nil {
			if _, exists := am.aggregatorServer.GetRegistry().GetServerInfo(service.GetName()); exists {
				continue // Already registered
			}
		}

		// Attempt registration
		if err := am.registerSingleServer(ctx, service.GetName()); err != nil {
			logging.Debug("Aggregator-Manager", "Retry registration failed for %s: %v", service.GetName(), err)
		} else {
			logging.Info("Aggregator-Manager", "Successfully registered %s on retry", service.GetName())
		}
	}
}

// registerPendingAuthFromService rebuilds a pending-auth registration from a
// service's own definition data (the same fields the orchestrator's
// auth-required hook registers, minus the 401-time AuthInfo, which
// core_auth_login re-discovers via the RFC 9728 probe when it is empty; a
// server that discovers a subject-scoped issuer gets the remembered issuer and
// a background lookup through RegisterServerPendingAuth).
func (am *AggregatorManager) registerPendingAuthFromService(service api.ServiceInfo) error {
	serviceData := service.GetServiceData()
	if serviceData == nil {
		return fmt.Errorf("no service data available for %s", service.GetName())
	}

	url, _ := serviceData["url"].(string)
	toolPrefix, _ := serviceData["toolPrefix"].(string)
	family, _ := serviceData["family"].(*api.MCPServerFamily)
	namespace, _ := serviceData["namespace"].(string)
	uid, _ := serviceData[api.ServiceDataUID].(string)
	createdAt, _ := serviceData[api.ServiceDataCreatedAt].(time.Time)
	meta, _ := serviceData["requestMeta"].(map[string]string)
	headers, _ := serviceData["headers"].(map[string]string)
	headersFrom, _ := serviceData["headersFrom"].([]api.MCPServerHeaderFrom)
	authConfig, _ := serviceData["auth"].(*api.MCPServerAuth)
	timeout, _ := serviceData["timeout"].(time.Duration)
	maxCallDuration, _ := serviceData["maxCallDuration"].(time.Duration)

	// Mirror the orchestrator hook's guard: a server that refuses muster's own
	// credential must not be registered for interactive authentication.
	definition := &api.MCPServer{Auth: authConfig, Headers: headers, HeadersFrom: headersFrom}
	if !definition.CanAuthenticateInteractively() {
		return fmt.Errorf("%s has no interactive login flow", service.GetName())
	}

	return am.RegisterServerPendingAuth(PendingAuthRegistration{
		ServerRegistration: ServerRegistration{
			Name:            service.GetName(),
			Namespace:       namespace,
			UID:             uid,
			CreatedAt:       createdAt,
			ToolPrefix:      toolPrefix,
			Family:          family,
			Timeout:         timeout,
			MaxCallDuration: maxCallDuration,
		},
		URL:         url,
		AuthConfig:  authConfig,
		RequestMeta: meta,
		Headers:     headers,
		HeadersFrom: headersFrom,
	})
}
