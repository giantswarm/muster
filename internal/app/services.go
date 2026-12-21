package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	mcpserverPkg "github.com/giantswarm/muster/v5/internal/mcpserver"
	aggregatorService "github.com/giantswarm/muster/v5/internal/services/aggregator"
	"github.com/giantswarm/muster/v5/internal/toolset"

	"github.com/giantswarm/muster/v5/internal/aggregator"
	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/callerwrite"
	"github.com/giantswarm/muster/v5/internal/client"
	"github.com/giantswarm/muster/v5/internal/config"
	"github.com/giantswarm/muster/v5/internal/events"
	"github.com/giantswarm/muster/v5/internal/metatools"
	"github.com/giantswarm/muster/v5/internal/musterevents"
	"github.com/giantswarm/muster/v5/internal/orchestrator"
	"github.com/giantswarm/muster/v5/internal/reconciler"
	"github.com/giantswarm/muster/v5/internal/services"
	"github.com/giantswarm/muster/v5/internal/workflow"
	"github.com/giantswarm/muster/v5/pkg/logging"

	ctrl "sigs.k8s.io/controller-runtime"
)

// Services holds all initialized services and APIs used by the application.
// This struct serves as the central registry for all core application components,
// providing access to service management, API interfaces, and runtime configuration.
//
// The Services struct follows the dependency injection pattern, ensuring that
// all components are properly initialized and registered before being made
// available to the application runtime.
//
// Field descriptions:
//   - Orchestrator: Core service orchestrator responsible for service lifecycle management
//   - OrchestratorAPI: API interface for orchestrator operations (start, stop, status)
//   - AggregatorPort: Port number where the MCP aggregator service is listening
//   - ReconcileManager: Reconciliation manager for automatic change detection
//
// Service Dependencies:
// The services are initialized in a specific order to handle dependencies:
//  1. Storage and tool interfaces (shared dependencies)
//  2. Service adapters and API registrations
//  3. Manager instances (Workflow, MCPServer)
//  4. Concrete service instances
//  5. Aggregator service (when enabled)
//  6. Reconciliation manager (for automatic change detection)
type Services struct {
	// Orchestrator manages the lifecycle of all registered services.
	// It handles service startup, shutdown, dependency resolution, and health monitoring.
	Orchestrator *orchestrator.Orchestrator

	// OrchestratorAPI provides programmatic access to orchestrator operations.
	// This interface allows other components to interact with service management
	// functionality through the central API layer.
	OrchestratorAPI api.OrchestratorAPI

	// ConfigAPI provides programmatic access to configuration management.
	// This interface enables runtime configuration updates, persistence,
	// and retrieval through the central API layer.
	ConfigAPI api.ConfigAPI

	// AggregatorPort specifies the port number for the MCP aggregator service.
	// This port is used by external MCP clients to connect to the aggregator
	// for tool discovery and execution.
	AggregatorPort int

	// ReconcileManager handles automatic detection and reconciliation of
	// configuration changes for MCPServers and Workflows.
	// This enables automatic synchronization between desired state (YAML/CRDs)
	// and actual state (running services).
	ReconcileManager *reconciler.Manager

	// StateChangeBridge bridges service state changes from the orchestrator to
	// the reconciliation system. This enables status sync when services change
	// state at runtime (e.g., crash, health check failure, restart).
	StateChangeBridge *reconciler.StateChangeBridge

	// Workflows drives every Workflow run; its worker resumes the runs due
	// on this replica.
	Workflows *workflow.Adapter
}

// InitializeServices creates and registers all required services for the application.
// This function implements the complete service initialization sequence, following
// the API Service Locator Pattern for clean separation of concerns.
//
// Initialization Sequence:
//  1. **Storage Setup**: Creates shared configuration storage for persistence
//  2. **API Interfaces**: Creates tool checker and caller for service integration
//  3. **Orchestrator**: Initializes the core service orchestrator
//  4. **Service Registry**: Sets up the service registry for dependency injection
//  5. **API Adapters**: Creates and registers all service adapters with the API layer
//  6. **Manager Initialization**: Creates managers for Workflow, MCPServer
//  7. **Definition Loading**: Loads component definitions from configuration directories
//  8. **Service Creation**: Creates concrete service instances based on definitions
//  9. **Aggregator Setup**: Initializes MCP aggregator service (when enabled)
//
// Configuration Handling:
//   - If cfg.ConfigPath is set: uses single-directory configuration loading
//   - If cfg.ConfigPath is empty: uses layered configuration approach
//
// Service Auto-registration:
// Services marked with AutoStart=true in their definitions are automatically
// registered with the orchestrator and will be started when the orchestrator starts.
//
// Error Handling:
// The function uses a fail-fast approach for critical components but continues
// initialization for optional components (logging warnings for failures).
// Critical failures include storage creation, orchestrator setup, and API registration.
//
// Aggregator Service:
// The MCP aggregator is enabled by default unless explicitly disabled in configuration.
// It provides MCP protocol support for external tool integration and discovery.
//
// Returns a fully initialized Services struct or an error if critical initialization fails.
func InitializeServices(cfg *Config) (*Services, error) {
	// Validate required configuration
	if cfg.ConfigPath == "" {
		return nil, fmt.Errorf("ConfigPath is required for service initialization")
	}

	// Create API-based tool checker and caller
	toolChecker := api.NewToolChecker()
	toolCaller := api.NewToolCaller()

	// Step 1: Create unified muster client once
	// This avoids redundant Kubernetes connection attempts and CRD validation
	musterClient, err := createMusterClientWithConfig(cfg.ConfigPath, cfg.Debug, *cfg.MusterConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create muster client: %w", err)
	}

	// The client is created first because the orchestrator needs its resolved
	// mode: the configured Kubernetes flag can still fall back to the
	// filesystem, and only the resolved mode decides whether stdio MCPServers
	// may be started (issue #1067).
	// Get namespace from config, defaulting to "default" if not specified.
	// It is muster's namespace: Workflow objects, events, the broker's
	// default Secret namespace and the servers for everyone live there.
	namespace := cfg.MusterConfig.Namespace
	if namespace == "" {
		namespace = "default"
	}

	// The scope applies in Kubernetes mode only: filesystem mode has no
	// namespaces and serves every definition it reads.
	var scope mcpserverPkg.Scope
	if musterClient.IsKubernetesMode() {
		if scope, err = mcpServerScope(cfg.MusterConfig, namespace); err != nil {
			return nil, err
		}
	}
	// MCPServer objects of other namespaces are served only when a namespace
	// selector or an organization principal names some.
	servesOtherNamespaces := scope.ServesOtherNamespaces()

	orchConfig := orchestrator.Config{
		Aggregator:     cfg.MusterConfig.Aggregator,
		KubernetesMode: musterClient.IsKubernetesMode(),
		Namespace:      namespace,
	}

	orch := orchestrator.New(orchConfig)

	// Get the service registry
	registry := orch.GetServiceRegistry()

	// Step 2: Create and register adapters using the muster client
	// This is critical - APIs need handlers to be registered first

	// Register service registry adapter
	registryAdapter := services.NewRegistryAdapter(registry)
	registryAdapter.Register()

	// Register orchestrator adapter
	orchAdapter := orchestrator.NewAPIAdapter(orch)
	orchAdapter.Register()

	// Register configuration adapter
	configAdapter := NewConfigAdapter(cfg.MusterConfig, "") // Empty path means auto-detect
	configAdapter.Register()

	// Register the event manager adapter. Event emission is a core feature and
	// is always enabled; it works in both Kubernetes (real Events) and
	// filesystem (on-disk event log) modes.
	eventAdapter := events.NewAdapter(musterClient, namespace)
	eventAdapter.Register()

	// In Kubernetes mode, session-initiated spec mutations — MCPServer and
	// Workflow create/update/delete plus CR-driven lifecycle — always write
	// with the caller's own dex id_token so k8s RBAC decides and the audit
	// log records the real user (issues #1056/#1057/#1069). When no
	// Kubernetes config is reachable the factory stays nil and mutations
	// fail with an explicit configuration error rather than falling back to
	// the SA. Filesystem mode has no apiserver and keeps writing through the
	// local client.
	var callerFactory callerwrite.ClientFactory
	if musterClient.IsKubernetesMode() {
		if restConfig, err := ctrl.GetConfig(); err == nil {
			callerFactory = callerwrite.NewKubernetesClientFactory(restConfig)
		} else {
			logging.Warn("Services", "kubernetes mode is active but no Kubernetes config is available for caller-identity writes: %v", err)
		}
	}

	coreTools := cfg.MusterConfig.CoreTools
	if err := coreTools.Validate(musterClient.IsKubernetesMode()); err != nil {
		return nil, err
	}

	// Create and register Workflow adapter using the muster client
	workflowAdapter := workflow.NewAdapterWithClient(musterClient, namespace, toolCaller, toolChecker, cfg.ConfigPath)
	if musterClient.IsKubernetesMode() {
		workflowAdapter.EnableWritesAsCaller(callerFactory, cfg.MusterConfig.WritesAsCaller.KubernetesAudience)
	}
	runStore, err := openWorkflowRunStore(context.Background(), cfg.MusterConfig.Postgres)
	if err != nil {
		return nil, err
	}
	retention, err := cfg.MusterConfig.WorkflowRuns.RetentionDuration()
	if err != nil {
		runStore.Close()
		return nil, err
	}
	workflowAdapter.UseRunStore(runStore, retention)
	workflowAdapter.Register()

	// muster's own MCP event types besides the run events the workflow
	// adapter serves: cron schedules and the bridge for tools without
	// events.
	musterevents.Register(musterevents.Options{})

	// Initialize and register MCPServer adapter using the muster client
	mcpServerAdapter := mcpserverPkg.NewAdapterWithClient(musterClient, namespace)
	mcpServerAdapter.SetScope(scope)
	if coreTools.MCPServer.ReadOnly {
		mcpServerAdapter.SetReadOnly(strings.TrimSpace(coreTools.MCPServer.Message))
	}
	if musterClient.IsKubernetesMode() {
		mcpServerAdapter.EnableWritesAsCaller(callerFactory, cfg.MusterConfig.WritesAsCaller.KubernetesAudience)
	}
	mcpServerAdapter.Register()

	// With MCPServer objects of other namespaces, muster lists servers as the
	// caller: a person sees the servers of the namespaces where RBAC lets them
	// list mcpservers (agent-permissions D9).
	if servesOtherNamespaces {
		if err := validateListsAsCaller(mergeOAuthServerConfig(cfg)); err != nil {
			return nil, err
		}
		api.RegisterMCPServerVisibility(mcpserverPkg.NewVisibility(mcpServerAdapter, callerFactory, cfg.MusterConfig.WritesAsCaller.KubernetesAudience, namespace))
	}

	// Initialize and register credentials adapter for loading OAuth client
	// credentials from secrets. An MCPServer never reads one of muster's own,
	// nor any while the admission policy is not in force (secretBinding).
	credentialsAdapter := mcpserverPkg.NewCredentialsAdapter(musterClient, credentialsOptions(cfg, namespace, musterClient.IsKubernetesMode())...)
	credentialsAdapter.Register()

	// The identities organizations' triggers and runs act as, which read
	// their client Secrets through the credentials adapter.
	if err := registerOrganizationPrincipals(mergeOAuthServerConfig(cfg), namespace); err != nil {
		return nil, err
	}
	// Where people's grants of provider Apps may be sent (spec.auth.grantApp),
	// recorded before the orchestrator starts any server.
	if err := registerGrantAppListing(config.ProviderAppsWithDefaults(cfg.MusterConfig.Aggregator.ProviderApps), cfg.MusterConfig.Outbound.PlainPrivateHosts()); err != nil {
		return nil, err
	}

	// The namespaces whose servers expose names without the namespace. They
	// are recorded before the orchestrator registers any server.
	if err := registerPlatformNamespaces(cfg.MusterConfig.PlatformNamespaces, namespace, mergeOAuthServerConfig(cfg).OrganizationPrincipals); err != nil {
		return nil, err
	}

	// The new adapter uses the unified client instead of the manager
	// MCPServer operations now work through CRDs (Kubernetes) or filesystem fallback
	// Note: Definition loading is now handled by the unified client automatically

	// Step 3: Create APIs that use the registered handlers
	orchestratorAPI := api.NewOrchestratorAPI()
	configAPI := api.NewConfigServiceAPI()

	// Step 4: Create and register actual services
	// Note: Service creation (including MCPServer services) is handled by the orchestrator
	// during its Start() method. The orchestrator manages dependencies and lifecycle.

	// With MCPServer objects of other namespaces, the reconciler's informer
	// closes mcpServersListed once it has listed them; the aggregator then
	// sweeps the sign-ins of organization namespaces whose servers went while
	// muster was down. Without the reconciler nothing lists them, and nothing
	// is swept at start.
	var mcpServersListed chan struct{}
	if servesOtherNamespaces && cfg.ConfigPath != "" {
		mcpServersListed = make(chan struct{})
	}

	// Need to get the service registry handler from the registry adapter
	registryHandler := api.GetServiceRegistry()
	if registryHandler != nil {
		// Merge OAuth MCP client/proxy config: serve command flags override config
		// file, but use config file as fallback. Start from the parsed config
		// value so fields without a flag override flow through untouched; a
		// field-by-field rebuild here silently dropped fields more than once.
		mergedOAuthMCPClientConfig := cfg.MusterConfig.Aggregator.OAuth.MCPClient
		mergedOAuthMCPClientConfig.Enabled = cfg.OAuthMCPClientEnabled || mergedOAuthMCPClientConfig.Enabled
		if cfg.OAuthMCPClientPublicURL != "" {
			mergedOAuthMCPClientConfig.PublicURL = cfg.OAuthMCPClientPublicURL
		}
		if cfg.OAuthMCPClientID != "" {
			mergedOAuthMCPClientConfig.ClientID = cfg.OAuthMCPClientID
		}
		// Forwards --extra-ca-file for the token-exchange internal-deployment heuristic
		mergedOAuthMCPClientConfig.ExtraCAFile = cfg.ExtraCAFile
		mergedOAuthMCPClientConfig.ServesOtherNamespaces = servesOtherNamespaces

		if err := registerGovernance(cfg.MusterConfig.Governance); err != nil {
			return nil, err
		}
		ttl, err := approvalTTL(cfg.MusterConfig.Approval)
		if err != nil {
			return nil, err
		}

		maxAge, err := approvalLastObservedMaxAge(cfg.MusterConfig.Approval)
		if err != nil {
			return nil, err
		}

		readyWait, err := serverReadyWait(cfg.MusterConfig.Aggregator.ServerReadyWait)
		if err != nil {
			return nil, err
		}

		if len(cfg.MusterConfig.Approval.HandoffClients) > 0 { //nolint:staticcheck // SA1019: read to warn about the deprecated name
			logging.Warn("Services", "approval.handoffClients is deprecated: name the clients in approval.trustedClients (both are read)")
		}

		// Convert config types
		aggConfig := aggregator.AggregatorConfig{
			ApprovalTTL:                ttl,
			ApprovalLastObservedMaxAge: maxAge,
			ApprovalInstallation:       cfg.MusterConfig.Approval.Installation,
			ApprovalTrustedClients:     cfg.MusterConfig.Approval.TrustedClientIDs(),
			Port:                       cfg.MusterConfig.Aggregator.Port,
			Host:                       cfg.MusterConfig.Aggregator.Host,
			Transport:                  cfg.MusterConfig.Aggregator.Transport,
			MusterPrefix:               cfg.MusterConfig.Aggregator.MusterPrefix,
			ServerReadyWait:            readyWait,
			Version:                    cfg.Version,
			ConfigDir:                  cfg.ConfigPath,
			Debug:                      cfg.Debug,
			OAuth:                      mergedOAuthMCPClientConfig,
			OAuthServer: aggregator.OAuthServerConfig{
				// serve command flag overrides config file if enabled
				Enabled: cfg.OAuthServerEnabled || cfg.MusterConfig.Aggregator.OAuth.Server.Enabled,
				Config:  mergeOAuthServerConfig(cfg),
			},
			Admin: aggregator.AdminConfig{
				Enabled:      cfg.MusterConfig.Aggregator.Admin.Enabled,
				Port:         cfg.MusterConfig.Aggregator.Admin.Port,
				BindAddress:  cfg.MusterConfig.Aggregator.Admin.BindAddress,
				AllowedHosts: cfg.MusterConfig.Aggregator.Admin.AllowedHosts,
			},
			CredentialProvider: cfg.MusterConfig.Aggregator.CredentialProvider,
			ProviderApps:       config.ProviderAppsWithDefaults(cfg.MusterConfig.Aggregator.ProviderApps),
			MusterNamespace:    cfg.MusterConfig.Namespace,
			MCPServersListed:   mcpServersListed,
		}

		// Set defaults if not specified
		if aggConfig.Port == 0 {
			aggConfig.Port = 8090
		}
		if aggConfig.Host == "" {
			aggConfig.Host = "localhost"
		}
		if aggConfig.Transport == "" {
			aggConfig.Transport = config.MCPTransportStreamableHTTP
		}
		if aggConfig.Admin.Enabled {
			if aggConfig.Admin.Port == 0 {
				aggConfig.Admin.Port = 9999
			}
			if aggConfig.Admin.BindAddress == "" {
				aggConfig.Admin.BindAddress = "127.0.0.1"
			}
			token, err := loadAdminToken(cfg.MusterConfig.Aggregator.Admin.TokenFile)
			if err != nil {
				return nil, err
			}
			aggConfig.Admin.Token = token
		}

		aggService := aggregatorService.NewAggregatorService(
			aggConfig,
			orchestratorAPI,
			registryHandler,
		)
		_ = registry.Register(aggService)

		// Create aggregator API adapter
		aggAdapter := aggregatorService.NewAPIAdapter(aggService)
		aggAdapter.Register()

		// Step 4b: Initialize meta-tools for server-side tool management (Issue #343)
		// The metatools adapter provides the MetaToolsHandler interface that the
		// metatools package uses. The aggregator is registered as the data provider
		// which gives the adapter access to list/call tools, resources, and prompts.
		//
		// Toolset presets are validated here, once, so a configuration that
		// redefines a built-in preset or composes an unknown one stops startup
		// with the preset named instead of surfacing as a request error later.
		toolsetPresets, err := toolset.NewRegistry(cfg.MusterConfig.ToolsetPresets)
		if err != nil {
			return nil, fmt.Errorf("invalid toolset presets: %w", err)
		}
		metaToolsAdapter := metatools.NewAdapter(metatools.WithPresets(toolsetPresets), metatools.WithServerLabels(metatools.MCPServerLabels))
		metaToolsAdapter.Register()
		logging.Info("Services", "Registered meta-tools adapter with toolset presets: %s", strings.Join(toolsetPresets.Names(), ", "))
	}

	// Step 5: Initialize reconciliation manager for automatic change detection
	var reconcileManager *reconciler.Manager
	if cfg.ConfigPath != "" {
		// The change detector watches the store the muster client reads from,
		// so its mode comes from the client that was actually created, not
		// from the configuration flag. Deriving the two independently is what
		// let a client that had fallen back to the filesystem run under a
		// detector that watched the apiserver: every existing CR arrived as
		// a create event, was looked up in the empty directory, and was
		// reconciled as deleted (issue #1143).
		watchMode := reconciler.WatchModeFromKubernetesFlag(musterClient.IsKubernetesMode())

		reconcileConfig := reconciler.ManagerConfig{
			Mode:           watchMode,
			FilesystemPath: cfg.ConfigPath,
			Namespace:      namespace,
			// MCPServer objects in all namespaces with a namespace selector;
			// MCPServer and Workflow objects in muster's namespace and the
			// organizations'.
			MCPServerNamespaces:    scope.Namespaces,
			OrganizationNamespaces: scope.Organizations,
			MCPServerSelector:      scope.Servers,
			Synced:                 mcpServersListed,
			WorkerCount:            2,
			MaxRetries:             5,
			Debug:                  cfg.Debug,
		}

		reconcileManager = reconciler.NewManager(reconcileConfig)

		// Get handlers for reconciler dependencies
		mcpServerMgr := api.GetMCPServerManager()
		if mcpServerMgr != nil {
			// Create and register MCPServer reconciler with status updater for CRD status sync
			// See ADR 007 for details on what status fields are synced
			mcpReconciler := reconciler.NewMCPServerReconciler(
				orchestratorAPI,
				mcpServerMgr,
				registryHandler,
			).WithStatusUpdater(musterClient, namespace)
			if err := reconcileManager.RegisterReconciler(mcpReconciler); err != nil {
				logging.Warn("Services", "Failed to register MCPServer reconciler: %v", err)
			}
		}

		// Get Workflow manager and register Workflow reconciler with status updater
		workflowMgr := api.GetWorkflow()
		if workflowMgr != nil {
			workflowReconciler := reconciler.NewWorkflowReconciler(workflowMgr).
				WithStatusUpdater(musterClient, namespace)
			if err := reconcileManager.RegisterReconciler(workflowReconciler); err != nil {
				logging.Warn("Services", "Failed to register Workflow reconciler: %v", err)
			}
		}

		// Create and register reconciler API adapter
		reconcileAdapter := reconciler.NewAdapter(reconcileManager)
		reconcileAdapter.Register()

		logging.Info("Services", "Initialized reconciliation manager in %s mode (config path %s)", watchMode, cfg.ConfigPath)
	}

	// Step 6: Create StateChangeBridge to sync runtime state changes to CRD status
	// This bridges service state changes from the orchestrator to the reconciliation system.
	var stateChangeBridge *reconciler.StateChangeBridge
	if reconcileManager != nil {
		stateChangeBridge = reconciler.NewStateChangeBridge(
			orchestratorAPI,
			reconcileManager,
			namespace,
		)
		logging.Info("Services", "Initialized state change bridge for runtime status sync")
	}

	return &Services{
		Orchestrator:      orch,
		OrchestratorAPI:   orchestratorAPI,
		ConfigAPI:         configAPI,
		AggregatorPort:    cfg.MusterConfig.Aggregator.Port,
		ReconcileManager:  reconcileManager,
		StateChangeBridge: stateChangeBridge,
		Workflows:         workflowAdapter,
	}, nil
}

// createMusterClientWithConfig creates a muster client with full configuration context.
// This avoids redundant Kubernetes connection attempts and CRD validation.
func createMusterClientWithConfig(configPath string, debug bool, musterConfig config.MusterConfig) (client.MusterClient, error) {
	if configPath == "" {
		// No config path specified, use default client creation
		return client.NewMusterClient()
	}

	// Get namespace from config, defaulting to "default" if not specified
	namespace := musterConfig.Namespace
	if namespace == "" {
		namespace = "default"
	}

	// The configured mode is binding in both directions. kubernetes=false
	// forces the filesystem for local development and tests. kubernetes=true
	// requires the apiserver: a Kubernetes client that cannot be created is a
	// startup error, never a fallback to the (empty) config directory — the
	// informer-driven reconciler would otherwise read every existing CR as
	// "not found" and delete its service (issue #1143).
	clientConfig := &client.MusterClientConfig{
		FilesystemPath:        configPath,
		Namespace:             namespace,
		ForceFilesystemMode:   !musterConfig.Kubernetes,
		RequireKubernetesMode: musterConfig.Kubernetes,
		Debug:                 debug,
	}

	musterClient, err := client.NewMusterClientWithConfig(clientConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create muster client with config path %s: %w", configPath, err)
	}

	return musterClient, nil
}

// mergeOAuthServerConfig merges OAuth server configuration from CLI flags and config file.
// CLI flags override config file settings where specified.
func mergeOAuthServerConfig(cfg *Config) config.OAuthServerConfig {
	serverCfg := cfg.MusterConfig.Aggregator.OAuth.Server

	// Override base URL from CLI if provided
	if cfg.OAuthServerBaseURL != "" {
		serverCfg.BaseURL = cfg.OAuthServerBaseURL
	}

	// Enable from CLI flag if specified
	if cfg.OAuthServerEnabled {
		serverCfg.Enabled = true
	}

	// Broker target secret refs without an explicit namespace resolve against
	// the muster namespace (same default the per-MCPServer tokenExchange
	// secret refs use via the MCPServer's own namespace).
	serverCfg.TokenExchangeBroker.DefaultSecretNamespace = cfg.MusterConfig.Namespace

	// Forward --extra-ca-file so the OAuth server can verify private-IP trusted
	// issuers / forwarded-token JWKS endpoints against the operator's internal
	// CA (mcp-oauth v1+ no longer reads http.DefaultTransport's RootCAs).
	serverCfg.ExtraCAFile = cfg.ExtraCAFile

	// The installation's private destinations of every guarded namespace,
	// which a principal audience may name over plain http. A host listed for
	// some namespaces only does not widen it.
	serverCfg.OutboundPrivateHosts = cfg.MusterConfig.Outbound.PlainPrivateHosts()

	return serverCfg
}

// Note: Removed the individual adapter creation functions as they're now replaced by the unified muster client approach

// Note: MCPServer service creation moved to orchestrator for proper dependency management

// validateListsAsCaller refuses to serve MCPServers outside muster's namespace
// (a namespace selector, mcpServerNamespaceSelector or
// mcpServerNamespaceSelectors, or organizationPrincipals) without muster's
// OAuth server on Dex: muster lists servers with the session's Dex ID token,
// and the Kubernetes API accepts no other (a Google token, or no token at all,
// would show every person no server).
func validateListsAsCaller(serverCfg config.OAuthServerConfig) error {
	if !serverCfg.Enabled || serverCfg.Provider != "dex" {
		return fmt.Errorf("serving MCPServers outside muster's namespace (mcpServerNamespaceSelector, mcpServerNamespaceSelectors or the namespaces of organizationPrincipals) needs muster's OAuth server with the dex provider (aggregator.oauth.server.enabled and provider: dex): muster lists MCP servers with the session's Dex ID token")
	}
	return nil
}

// serverReadyWait parses aggregator.serverReadyWait: empty is
// config.DefaultServerReadyWait, "0" is no bound.
func serverReadyWait(raw string) (time.Duration, error) {
	if raw == "" {
		return config.DefaultServerReadyWait, nil
	}
	wait, err := time.ParseDuration(raw)
	if err != nil || wait < 0 {
		return 0, fmt.Errorf("aggregator.serverReadyWait %q must be a duration of 0 or more", raw)
	}
	return wait, nil
}
