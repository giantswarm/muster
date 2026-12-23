package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	mcpserverPkg "github.com/giantswarm/muster/v5/internal/mcpserver"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/clock"
	"github.com/giantswarm/muster/v5/internal/config"
	"github.com/giantswarm/muster/v5/internal/services"
	"github.com/giantswarm/muster/v5/internal/services/mcpserver"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// StopReason tracks why a service was stopped.
type StopReason int

const (
	StopReasonManual StopReason = iota
	StopReasonDependency
)

// RetryInterval is the interval at which the orchestrator checks for failed
// servers to retry. Overridable via MUSTER_ORCHESTRATOR_RETRY_INTERVAL (a Go
// duration, e.g. "1s") so the integration test harness can pick up expired
// backoffs promptly instead of waiting for the next production-length tick.
var RetryInterval = config.DurationFromEnv("MUSTER_ORCHESTRATOR_RETRY_INTERVAL", 30*time.Second)

// MaxConcurrentRetries limits the number of MCPServers that can be retried simultaneously.
// This prevents a "thundering herd" scenario where many failed servers retry at once,
// potentially overwhelming the system or upstream services.
const MaxConcurrentRetries = 5

// ShutdownTimeout bounds how long Stop waits for the services to stop. It
// stays below the pod's default termination grace period (30 s), so muster
// exits on its own rather than by SIGKILL.
var ShutdownTimeout = 20 * time.Second

// Orchestrator manages the lifecycle of static services registered in the
// service registry (MCPServer services and the aggregator service).
type Orchestrator struct {
	registry services.ServiceRegistry

	// Configuration
	aggregator config.AggregatorConfig

	// kubernetesMode mirrors the MusterClient's mode, so MCPServer services
	// are constructed knowing whether stdio is allowed at all (issue #1067).
	kubernetesMode bool

	// namespace is muster's namespace: a server outside it gets no identity
	// from muster, reads Secrets of its own namespace only and gives way to a
	// server in it that takes its exposed names.
	namespace string

	// Service tracking
	stopReasons map[string]StopReason

	// State change event subscribers
	stateChangeSubscribers []chan<- ServiceStateChangedEvent

	// Context for cancellation: ctx is the services' context, cancelled only
	// once Stop has stopped them; loopCancel ends the maintenance loop alone.
	ctx        context.Context
	cancelFunc context.CancelFunc
	loopCancel context.CancelFunc

	// shutdownTimeout bounds Stop. New copies it from ShutdownTimeout.
	shutdownTimeout time.Duration

	// retryInterval and healthCheckInterval pace the maintenance loop. New
	// copies them from RetryInterval and HealthCheckInterval, so a running
	// loop never reads a package variable.
	retryInterval       time.Duration
	healthCheckInterval time.Duration

	// WaitGroup for tracking in-flight retry and health-probe goroutines
	retryWg sync.WaitGroup

	// loopWg tracks the maintenance loop that Start launches, so Stop returns
	// only once the loop and its in-flight retries and probes have finished.
	loopWg sync.WaitGroup

	mu sync.RWMutex
}

// Config holds the configuration for the orchestrator.
type Config struct {
	Aggregator config.AggregatorConfig

	// KubernetesMode reports whether muster runs against an apiserver. It comes
	// from the MusterClient rather than from the config flag, so a configured
	// Kubernetes mode that fell back to the filesystem keeps stdio working.
	KubernetesMode bool

	// Namespace is muster's namespace (the configured namespace setting).
	Namespace string
}

// New creates a new orchestrator.
func New(cfg Config) *Orchestrator {
	registry := services.NewRegistry()

	return &Orchestrator{
		registry:               registry,
		aggregator:             cfg.Aggregator,
		kubernetesMode:         cfg.KubernetesMode,
		namespace:              cfg.Namespace,
		retryInterval:          RetryInterval,
		healthCheckInterval:    HealthCheckInterval,
		shutdownTimeout:        ShutdownTimeout,
		stopReasons:            make(map[string]StopReason),
		stateChangeSubscribers: make([]chan<- ServiceStateChangedEvent, 0),
	}
}

// Start initializes and starts all registered static services and creates
// auto-start MCPServer services from MCPServer definitions.
func (o *Orchestrator) Start(ctx context.Context) error {
	o.ctx, o.cancelFunc = context.WithCancel(ctx)

	staticServices := o.registry.GetAll()

	o.setupStateChangeNotifications(staticServices)

	for _, service := range staticServices {
		go func(svc services.Service) {
			if err := svc.Start(o.ctx); err != nil {
				logging.Error("Orchestrator", err, "Failed to start static service: %s", svc.GetName())
			} else {
				logging.Info("Orchestrator", "Started static service: %s", svc.GetName())
			}
		}(service)
	}

	if err := o.processAutoStartMCPServers(ctx); err != nil {
		logging.Error("Orchestrator", err, "Failed to process auto-start MCPServers")
	}

	var loopCtx context.Context
	loopCtx, o.loopCancel = context.WithCancel(o.ctx)
	o.loopWg.Add(1)
	go func() {
		defer o.loopWg.Done()
		o.retryFailedMCPServers(loopCtx)
	}()

	logging.Info("Orchestrator", "Started orchestrator with %d static services", len(staticServices))
	return nil
}

// processAutoStartMCPServers creates and registers MCPServer services for every
// MCPServer definition that has AutoStart=true and is not suspended.
//
// A definition with Suspended=true is held down on purpose (spec.suspended is
// what core_service_stop and a portal's Deactivate write), so it is neither
// registered nor started here. Before, the boot pass started it and the
// reconciler's first pass stopped it again: per restart and per suspended
// server one connection attempt against a backend the operator had switched
// off, a MCPServerStarting and a MCPServerStopped event, status.lastAttempt
// moved to the boot time, and -- when the connect won the race against the
// stop -- a window in which the deactivated server's tools were callable
// (issue #1216). The reconciler marks the definition suspended on its first
// pass and StartService registers it lazily when spec.suspended goes back to
// false, so a later resume needs nothing from boot.
//
// The reconciler's first pass runs concurrently with this loop (the reconcile
// manager starts before the orchestrator). For a definition the loop has not
// reached yet it finds no service and StartService registers it lazily; when
// the loop then gets there, Register refuses the duplicate. That is not a
// failure: the service exists and the caller that registered it is starting
// it, so the loop moves on at debug level (issue #1222).
func (o *Orchestrator) processAutoStartMCPServers(ctx context.Context) error {
	mcpServerMgr := api.GetMCPServerManager()
	if mcpServerMgr == nil {
		logging.Debug("Orchestrator", "MCPServerManager not available through API, skipping MCPServer service creation")
		return nil
	}

	mcpServers, err := mcpServerMgr.ListMCPServers(ctx)
	if err != nil {
		return fmt.Errorf("list MCPServer definitions for auto-start processing: %w", err)
	}
	logging.Info("Orchestrator", "Found %d MCPServer definitions for auto-start processing", len(mcpServers))

	for _, mcpServerInfo := range mcpServers {
		if !mcpServerInfo.AutoStart {
			logging.Debug("Orchestrator", "Skipping MCPServer %s: AutoStart=false", mcpServerInfo.ServerKey())
			continue
		}
		if mcpServerInfo.Suspended {
			logging.Debug("Orchestrator", "Skipping MCPServer %s: Suspended=true", mcpServerInfo.ServerKey())
			continue
		}

		if err := o.createMCPServerService(ctx, mcpServerInfo); err != nil {
			if errors.Is(err, services.ErrServiceAlreadyRegistered) {
				logging.Debug("Orchestrator", "MCPServer %s was registered through StartService while the boot pass ran; that caller starts it", mcpServerInfo.ServerKey())
				continue
			}
			logging.Error("Orchestrator", err, "Failed to create MCPServer service: %s", mcpServerInfo.ServerKey())
		}
	}

	return nil
}

// createMCPServerService creates an MCPServer service from MCPServerInfo,
// registers it, and starts it asynchronously.
func (o *Orchestrator) createMCPServerService(ctx context.Context, mcpServerInfo api.MCPServerInfo) error {
	logging.Info("Orchestrator", "Creating MCPServer service: %s", mcpServerInfo.ServerKey())

	mcpService, err := o.registerMCPServerService(mcpServerInfo)
	if err != nil {
		return err
	}

	// Start the service immediately since the orchestrator's Start() method
	// has already started static services and won't start newly registered ones
	go func() {
		if err := mcpService.Start(ctx); err != nil {
			if api.IsAuthRequiredError(err) {
				// Pending auth registration happens in the auth-required hook.
				return
			}
			if errors.Is(err, services.ErrStopRequested) || errors.Is(err, services.ErrServiceRemoved) {
				logging.Debug("Orchestrator", "MCPServer %s was stopped or removed while starting: %v", mcpServerInfo.ServerKey(), err)
				return
			}
			logging.Error("Orchestrator", err, "Failed to start MCPServer service: %s", mcpServerInfo.ServerKey())
		} else {
			logging.Info("Orchestrator", "Started MCPServer service: %s", mcpServerInfo.ServerKey())
		}
	}()

	logging.Info("Orchestrator", "Successfully created and registered MCPServer service: %s", mcpServerInfo.ServerKey())
	return nil
}

// registerMCPServerService creates an MCPServer service from MCPServerInfo and
// registers it in the service registry without starting it.
func (o *Orchestrator) registerMCPServerService(mcpServerInfo api.MCPServerInfo) (services.Service, error) {
	// Refused definitions are not registered at all: an entry in the registry
	// would be retried by the backoff loop and startable through the
	// imperative service tools, both of which would keep re-attempting a
	// subprocess muster must not spawn in this mode (issue #1067).
	if err := api.ValidateStdioAllowed(mcpServerInfo.Type, o.kubernetesMode); err != nil {
		return nil, err
	}
	// A definition written before the credential rule existed is refused the
	// same way, so it never connects once with the credential inline.
	if err := api.ValidateNoInlineCredential(mcpServerInfo.Type, mcpServerInfo.URL, mcpServerInfo.Headers, mcpServerInfo.Env, o.kubernetesMode); err != nil {
		return nil, err
	}
	// The reconciler refuses the same definitions; the boot pass and a lazy
	// registration run before its first pass, so they check too. Otherwise a
	// server outside muster's namespace that asks for an identity, or that
	// names a Secret of another namespace, would connect once.
	// Filesystem mode has no namespaces: its store gives every definition
	// "default", whatever muster's namespace is.
	serverNamespace := ""
	if o.kubernetesMode {
		serverNamespace = mcpServerInfo.Namespace
	}
	if err := api.ValidateServerNamespace(serverNamespace, o.namespace, mcpServerInfo.Family, mcpServerInfo.Auth); err != nil {
		return nil, err
	}
	if manager := api.GetMCPServerManager(); manager != nil {
		if err := api.ValidateNotShadowed(o.ctx, serverNamespace, mcpServerInfo.Name, mcpServerInfo.ToolPrefix, o.namespace, manager.ListMCPServers); err != nil {
			return nil, err
		}
	}
	if err := api.ValidateSecretNamespaces(serverNamespace, o.namespace, mcpServerInfo.Auth); err != nil {
		return nil, err
	}

	apiDef := mcpServerInfo.ToMCPServer()

	// The auth-required hook registers pending auth before the state-change event
	// is published so that the aggregator registry is populated before any
	// subscriber (e.g. the reconciler or the test readiness check) observes the
	// Auth Required state.
	mcpService, err := mcpserver.NewService(apiDef,
		mcpserver.WithAuthRequiredHook(o.handleAuthRequiredServer),
		mcpserver.WithKubernetesMode(o.kubernetesMode))
	if err != nil {
		return nil, fmt.Errorf("failed to create MCPServer service: %w", err)
	}

	mcpService.SetStateChangeCallback(o.createStateChangeCallback())

	if err := o.registry.Register(mcpService); err != nil {
		return nil, fmt.Errorf("failed to register MCPServer service: %w", err)
	}

	return mcpService, nil
}

// registerMCPServerFromDefinition lazily registers an MCPServer service for a
// definition that appeared after orchestrator boot (e.g. a CR applied at
// runtime) or that the boot pass has not reached yet when the reconciler's
// first pass asks for it. Boot-time registration only covers definitions that
// existed when the orchestrator started; without this, StartService would
// fail with "service not found" until the process restarts (issue #680).
func (o *Orchestrator) registerMCPServerFromDefinition(name string) (services.Service, error) {
	mcpServerMgr := api.GetMCPServerManager()
	if mcpServerMgr == nil {
		return nil, fmt.Errorf("service %s not found", name)
	}

	mcpServerInfo, err := mcpServerMgr.GetMCPServer(o.ctx, name)
	if err != nil || mcpServerInfo == nil {
		return nil, fmt.Errorf("service %s not found", name)
	}

	logging.Info("Orchestrator", "Registering MCPServer service for definition created at runtime: %s", name)
	return o.registerMCPServerService(*mcpServerInfo)
}

// handleAuthRequiredServer registers a server that requires OAuth authentication
// with the aggregator in pending auth state. It receives the service's current
// definition so that registrations after a configuration update and restart
// carry the updated URL, tool prefix, family, and auth settings.
func (o *Orchestrator) handleAuthRequiredServer(definition *api.MCPServer, authErr *mcpserverPkg.AuthRequiredError) {
	// The service layer already declines to report auth-required for a server
	// that refuses muster's own credential, so this hook should never see one.
	// Refuse it anyway: registering here sets ServerInfo.AuthConfig, which flips
	// RequiresSessionAuth to true and routes every later call through the
	// session-scoped clients — and those carry no signing transport, so the
	// server would stay broken for the process lifetime while telling users to
	// run core_auth_login against an endpoint that has no OAuth.
	if !definition.CanAuthenticateInteractively() {
		logging.Error("Orchestrator", nil,
			"Refusing to register MCPServer %s for interactive auth: muster sends a credential of its own. "+
				"This should have been classified as a connection failure earlier.", definition.Name)
		return
	}

	authInfo := &api.AuthInfo{
		Issuer:              authErr.AuthInfo.Issuer,
		Scope:               authErr.AuthInfo.Scope,
		ResourceMetadataURL: authErr.AuthInfo.ResourceMetadataURL,
		Resource:            authErr.AuthInfo.Resource,
	}

	operationTimeout, _ := definition.OperationTimeout()
	if err := o.registerPendingAuthWithRetry(api.PendingAuthRegistration{
		Name:            definition.Name,
		Namespace:       definition.Namespace,
		UID:             definition.UID,
		CreatedAt:       definition.CreatedAt,
		URL:             definition.URL,
		ToolPrefix:      definition.ToolPrefix,
		Family:          definition.Family,
		AuthInfo:        authInfo,
		AuthConfig:      definition.Auth,
		RequestMeta:     definition.RequestMeta,
		Headers:         definition.Headers,
		HeadersFrom:     definition.HeadersFrom,
		Timeout:         operationTimeout,
		MaxCallDuration: definition.ProgressMaxDuration(),
	}); err != nil {
		logging.Error("Orchestrator", err, "Failed to register pending auth server: %s", definition.Name)
		return
	}

	if definition.Auth != nil && definition.Auth.ForwardToken {
		logging.Info("Orchestrator", "Registered MCPServer %s in pending auth state (SSO token forwarding enabled)", definition.Name)
	} else {
		logging.Info("Orchestrator", "Registered MCPServer %s in pending auth state with synthetic auth tool", definition.Name)
	}
}

// pendingAuthRegistrationInterval and pendingAuthRegistrationTimeout bound the
// wait in registerPendingAuthWithRetry for the aggregator to come up.
const (
	pendingAuthRegistrationInterval = 100 * time.Millisecond
	pendingAuthRegistrationTimeout  = 30 * time.Second
)

// registerPendingAuthWithRetry registers a pending-auth server with the
// aggregator, waiting for the aggregator to become available first.
//
// Orchestrator.Start launches static services (including the aggregator) and
// MCPServer services as concurrent fire-and-forget goroutines, so a fast 401
// probe can reach the auth-required hook before the aggregator manager exists.
// Dropping the registration in that window stranded the server: its service
// state still became Auth Required (so instance-readiness checks passed), but
// core_auth_login answered "Server not found" for the life of the process
// (issue #1110).
//
// Waiting here is safe and correct: the hook runs synchronously in the
// MCPServer service's own start goroutine, before UpdateState(StateAuthRequired),
// so the server only reports Auth Required once core_auth_login can actually
// find it. The wait is bounded; if the aggregator still isn't up after the
// timeout the caller logs the error and the aggregator manager's periodic
// reconciliation heals the missing registration once it starts.
func (o *Orchestrator) registerPendingAuthWithRetry(registration api.PendingAuthRegistration) error {
	var lastErr error

	deadline := time.NewTimer(pendingAuthRegistrationTimeout)
	defer deadline.Stop()
	ticker := time.NewTicker(pendingAuthRegistrationInterval)
	defer ticker.Stop()

	for {
		if aggregator := api.GetAggregator(); aggregator == nil {
			lastErr = fmt.Errorf("aggregator not available")
		} else if lastErr = aggregator.RegisterServerPendingAuth(registration); lastErr == nil {
			return nil
		}

		select {
		case <-o.ctx.Done():
			return fmt.Errorf("orchestrator shutting down while waiting to register pending auth server %s: %w", registration.Name, lastErr)
		case <-deadline.C:
			return fmt.Errorf("timed out after %s waiting for the aggregator to accept the pending auth registration for %s: %w",
				pendingAuthRegistrationTimeout, registration.Name, lastErr)
		case <-ticker.C:
		}
	}
}

// setupStateChangeNotifications configures services to notify the orchestrator of state changes.
func (o *Orchestrator) setupStateChangeNotifications(svcs []services.Service) {
	for _, service := range svcs {
		service.SetStateChangeCallback(o.createStateChangeCallback())
		logging.Debug("Orchestrator", "Set up state change notifications for service: %s", service.GetName())
	}
}

// createStateChangeCallback creates a state change callback that publishes events.
func (o *Orchestrator) createStateChangeCallback() services.StateChangeCallback {
	return func(name string, oldState, newState services.ServiceState, health services.HealthStatus, err error) {
		o.publishStateChangeEvent(name, oldState, newState, health, err)
	}
}

// publishStateChangeEvent publishes a state change event to all subscribers.
func (o *Orchestrator) publishStateChangeEvent(name string, oldState, newState services.ServiceState, health services.HealthStatus, err error) {
	service, exists := o.registry.Get(name)
	if !exists {
		return
	}

	logging.Debug("Orchestrator", "Service %s state changed: %s -> %s (health: %s)", name, oldState, newState, health)

	event := ServiceStateChangedEvent{
		Name:        name,
		ServiceType: string(service.GetType()),
		OldState:    string(oldState),
		NewState:    string(newState),
		Health:      string(health),
		Error:       err,
		Timestamp:   time.Now().Unix(),
	}

	o.mu.RLock()
	subscribers := make([]chan<- ServiceStateChangedEvent, len(o.stateChangeSubscribers))
	copy(subscribers, o.stateChangeSubscribers)
	o.mu.RUnlock()

	for _, subscriber := range subscribers {
		select {
		case subscriber <- event:
		default:
			logging.Debug("Orchestrator", "Subscriber blocked, skipping event for service %s", name)
		}
	}
}

// retryFailedMCPServers runs the periodic MCPServer maintenance loop until ctx
// is done: every retryInterval it attempts to reconnect servers that failed
// due to transient connectivity issues, respecting the exponential backoff
// calculated by the service, and every healthCheckInterval it probes the
// connected ones (see health_check.go).
func (o *Orchestrator) retryFailedMCPServers(ctx context.Context) {
	ticker := clock.NewTicker(o.retryInterval)
	defer ticker.Stop()
	healthTicker := clock.NewTicker(o.healthCheckInterval)
	defer healthTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			logging.Debug("Orchestrator", "Stopping failed MCPServer retry loop, waiting for in-flight retries")
			o.retryWg.Wait()
			logging.Debug("Orchestrator", "All in-flight retries completed")
			return
		case <-ticker.C:
			done := clock.Track("orchestrator retry tick")
			o.attemptReconnectFailedServers(ctx)
			done()
		case <-healthTicker.C:
			done := clock.Track("orchestrator health tick")
			o.checkConnectedServersHealth(ctx)
			done()
		}
	}
}

// attemptReconnectFailedServers checks all MCPServer services for failed/unreachable
// ones and attempts to reconnect them if their backoff period has expired.
// It limits concurrent retries to MaxConcurrentRetries to prevent thundering herd.
func (o *Orchestrator) attemptReconnectFailedServers(ctx context.Context) {
	mcpServers := o.registry.GetByType(services.TypeMCPServer)

	var eligibleServices []services.Service
	for _, svc := range mcpServers {
		if o.shouldAttemptRetry(svc) {
			eligibleServices = append(eligibleServices, svc)
		}
	}

	retryCount := len(eligibleServices)
	if retryCount > MaxConcurrentRetries {
		logging.Info("Orchestrator", "Limiting retry batch from %d to %d services (MaxConcurrentRetries)", retryCount, MaxConcurrentRetries)
		eligibleServices = eligibleServices[:MaxConcurrentRetries]
	}

	for _, svc := range eligibleServices {
		logging.Info("Orchestrator", "Attempting to reconnect failed MCPServer: %s (backoff expired)", svc.GetName())

		o.retryWg.Add(1)
		untrack := clock.Track("orchestrator reconnect")
		go func(service services.Service) {
			defer o.retryWg.Done()
			defer untrack()

			if ctx.Err() != nil {
				logging.Debug("Orchestrator", "Context cancelled, skipping retry for %s", service.GetName())
				return
			}

			if err := service.Restart(o.ctx); err != nil {
				if api.IsAuthRequiredError(err) {
					// Pending auth registration happens in the auth-required hook inside Start.
					return
				}
				if errors.Is(err, services.ErrStopRequested) || errors.Is(err, services.ErrServiceRemoved) {
					logging.Debug("Orchestrator", "MCPServer %s was stopped or removed while reconnecting: %v", service.GetName(), err)
					return
				}
				logging.Warn("Orchestrator", "Failed to reconnect MCPServer %s: %v (will retry after backoff)", service.GetName(), err)
			} else {
				logging.Info("Orchestrator", "Successfully reconnected MCPServer: %s", service.GetName())
			}
		}(svc)
	}
}

// shouldAttemptRetry checks if a service should be retried based on its state and backoff timing.
// Returns true if the service is in a failed/unreachable state and its backoff period has expired.
func (o *Orchestrator) shouldAttemptRetry(svc services.Service) bool {
	state := svc.GetState()

	if state != services.StateFailed && state != services.StateUnreachable {
		return false
	}

	dataProvider, ok := svc.(services.ServiceDataProvider)
	if !ok {
		return false
	}

	serviceData := dataProvider.GetServiceData()
	if serviceData == nil {
		return false
	}

	nextRetryRaw, hasRetry := serviceData[api.ServiceDataNextRetryAfter]
	if !hasRetry {
		logging.Debug("Orchestrator", "No retry backoff set for %s, skipping automatic retry", svc.GetName())
		return false
	}

	nextRetry, ok := nextRetryRaw.(time.Time)
	if !ok {
		logging.Debug("Orchestrator", "Invalid nextRetryAfter type for %s, skipping", svc.GetName())
		return false
	}

	if clock.Now().Before(nextRetry) {
		logging.Debug("Orchestrator", "Backoff not expired for %s (retry after %v)", svc.GetName(), nextRetry)
		return false
	}

	return true
}

// StartService starts a specific service by name.
// For MCP servers, this method waits for the server to be fully registered
// with the aggregator before returning, ensuring that tools are available.
func (o *Orchestrator) StartService(name string) error {
	service, exists := o.registry.Get(name)
	if !exists {
		// MCPServer definitions created after boot are not in the registry
		// yet; register them lazily before starting.
		var err error
		service, err = o.registerMCPServerFromDefinition(name)
		if err != nil {
			return err
		}
	}

	if err := service.Start(o.ctx); err != nil {
		return fmt.Errorf("failed to start service %s: %w", name, err)
	}

	if service.GetType() == services.TypeMCPServer {
		if err := o.waitForMCPServerRegistration(name); err != nil {
			logging.Warn("Orchestrator", "MCP server %s started but registration wait failed: %v", name, err)
		}
	}

	logging.Info("Orchestrator", "Started service: %s", name)
	return nil
}

// waitForMCPServerRegistration waits until the aggregator's registry entry for
// the server's key lists at least one tool, whatever prefix the tools are
// exposed under.
func (o *Orchestrator) waitForMCPServerRegistration(serverName string) error {
	aggregator := api.GetAggregator()
	if aggregator == nil {
		return fmt.Errorf("aggregator not available")
	}

	timeout := 5 * time.Second
	interval := 50 * time.Millisecond
	deadline := time.Now().Add(timeout)

	for time.Now().Before(deadline) {
		if aggregator.ServerHasTools(serverName) {
			logging.Debug("Orchestrator", "MCP server %s registered with aggregator", serverName)
			return nil
		}

		time.Sleep(interval)
	}

	return fmt.Errorf("timeout waiting for MCP server %s to register with aggregator", serverName)
}

// StopService stops a specific service by name.
func (o *Orchestrator) StopService(name string) error {
	service, exists := o.registry.Get(name)
	if !exists {
		return fmt.Errorf("service %s not found", name)
	}

	if err := service.Stop(o.ctx); err != nil {
		return fmt.Errorf("failed to stop service %s: %w", name, err)
	}

	logging.Info("Orchestrator", "Stopped service: %s", name)
	return nil
}

// RemoveService stops a service and removes it from the registry.
// This is used when a service definition is deleted, so that a later
// re-create with the same name is reconciled as a fresh service instead
// of matching the stale registry entry.
func (o *Orchestrator) RemoveService(name string) error {
	service, exists := o.registry.Get(name)
	if !exists {
		return api.NewServiceNotFoundError(name)
	}

	// A Remover refuses every later start, so a retry or a boot start that
	// still holds the service cannot reconnect it once it is unregistered.
	stop := service.Stop
	if remover, ok := service.(services.Remover); ok {
		stop = remover.Remove
	}
	if err := stop(o.ctx); err != nil {
		return fmt.Errorf("failed to stop service %s: %w", name, err)
	}

	if err := o.registry.Unregister(name); err != nil {
		return err
	}

	o.deregisterFromAggregator(name)

	logging.Info("Orchestrator", "Removed service: %s", name)
	return nil
}

// deregisterFromAggregator drops a removed service's aggregator registration.
//
// The aggregator normally deregisters on service state-change events, but it
// deliberately ignores those for servers in auth_required state so that a
// server waiting for OAuth keeps the pending-auth entry handleAuthRequiredServer
// created for it. Removing the service produces exactly such an event — Stop
// publishes a state change the aggregator declines to act on — so without this
// call the entry outlives the definition and keeps prompting for a sign-in to a
// server that no longer exists (issue #1093).
//
// Servers that were never registered (autoStart=false, or removed while
// starting) report "not found"; that is the expected outcome for them, not a
// failure worth surfacing.
func (o *Orchestrator) deregisterFromAggregator(name string) {
	aggregator := api.GetAggregator()
	if aggregator == nil {
		return
	}

	if err := aggregator.DeregisterServer(name); err != nil {
		logging.Debug("Orchestrator", "Nothing to deregister from aggregator for %s: %v", name, err)
	}
}

// RestartService restarts a specific service by name.
func (o *Orchestrator) RestartService(name string) error {
	service, exists := o.registry.Get(name)
	if !exists {
		return fmt.Errorf("service %s not found", name)
	}

	if err := service.Restart(o.ctx); err != nil {
		return fmt.Errorf("failed to restart service %s: %w", name, err)
	}

	logging.Info("Orchestrator", "Restarted service: %s", name)
	return nil
}

// GetServiceRegistry returns the service registry.
func (o *Orchestrator) GetServiceRegistry() services.ServiceRegistry {
	return o.registry
}

// SubscribeToStateChanges returns a channel for state change events.
func (o *Orchestrator) SubscribeToStateChanges() <-chan ServiceStateChangedEvent {
	eventChan := make(chan ServiceStateChangedEvent, 100)
	o.mu.Lock()
	o.stateChangeSubscribers = append(o.stateChangeSubscribers, eventChan)
	o.mu.Unlock()
	return eventChan
}

// ServiceStateChangedEvent represents a service state change event.
type ServiceStateChangedEvent struct {
	Name        string
	ServiceType string
	OldState    string
	NewState    string
	Health      string
	Error       error
	Timestamp   int64
}

// GetServiceStatus returns the status of a specific service.
func (o *Orchestrator) GetServiceStatus(name string) (*ServiceStatus, error) {
	service, exists := o.registry.Get(name)
	if !exists {
		return nil, fmt.Errorf("service %s not found", name)
	}

	return &ServiceStatus{
		Name:   name,
		Type:   string(service.GetType()),
		State:  string(service.GetState()),
		Health: string(service.GetHealth()),
		Error:  service.GetLastError(),
	}, nil
}

// GetAllServices returns status for all services.
func (o *Orchestrator) GetAllServices() []ServiceStatus {
	svcs := o.registry.GetAll()
	statuses := make([]ServiceStatus, len(svcs))

	for i, service := range svcs {
		statuses[i] = ServiceStatus{
			Name:   service.GetName(),
			Type:   string(service.GetType()),
			State:  string(service.GetState()),
			Health: string(service.GetHealth()),
			Error:  service.GetLastError(),
		}
	}

	return statuses
}

// ServiceStatus represents the status of a service.
type ServiceStatus struct {
	Name   string
	Type   string
	State  string
	Health string
	Error  error
}
