package reconciler

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"

	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/servericon"
	"github.com/giantswarm/muster/v5/pkg/logging"
	"github.com/giantswarm/muster/v5/pkg/observability"
)

// MCPServerManager is an interface for accessing MCPServer definitions.
// This is an alias for the api.MCPServerManagerHandler interface.
type MCPServerManager interface {
	ListMCPServers(ctx context.Context) ([]api.MCPServerInfo, error)
	GetMCPServer(ctx context.Context, name string) (*api.MCPServerInfo, error)
}

// MCPServerReconciler reconciles MCPServer resources.
//
// It ensures that MCPServer definitions (from CRDs or YAML files) are
// synchronized with the running services managed by the orchestrator.
//
// Reconciliation logic:
//   - Create: Register and start a new MCPServer service
//   - Update: Update the service configuration and restart if needed
//   - Delete: Stop and unregister the MCPServer service
//
// After each reconciliation, the reconciler syncs the service state
// back to the CRD's Status field. See ADR 007 for details.
type MCPServerReconciler struct {
	BaseStatusConfig

	// orchestratorAPI provides access to service lifecycle management
	orchestratorAPI api.OrchestratorAPI

	// mcpServerManager provides access to MCPServer definitions
	mcpServerManager MCPServerManager

	// serviceRegistry provides access to running services
	serviceRegistry api.ServiceRegistryHandler

	// suspendedMu guards suspended.
	suspendedMu sync.Mutex

	// suspended tracks servers currently held down because spec.suspended is
	// true, so that the transition back to false is recognized as a resume and
	// the service is started again — including autoStart=false servers that
	// were running when they were suspended. Level-triggered "!suspended →
	// start" is not an option: it would also start servers stopped through the
	// imperative core_service_stop path, which still exists for filesystem
	// mode (issue #1057 switched the tools over only for caller writes).
	// ponytail: in-memory only — a suspend+resume that both happen while
	// muster is down degrades to autoStart semantics, same as any stopped
	// service across a restart.
	suspended map[string]bool

	// stateMetrics publishes status.state as OTel metrics so a server stuck in
	// Failed is alertable, not just visible to whoever runs kubectl.
	stateMetrics *mcpServerStateMetrics
}

// NewMCPServerReconciler creates a new MCPServer reconciler.
func NewMCPServerReconciler(
	orchestratorAPI api.OrchestratorAPI,
	mcpServerManager MCPServerManager,
	serviceRegistry api.ServiceRegistryHandler,
) *MCPServerReconciler {
	return &MCPServerReconciler{
		BaseStatusConfig: BaseStatusConfig{Namespace: DefaultNamespace},
		orchestratorAPI:  orchestratorAPI,
		mcpServerManager: mcpServerManager,
		serviceRegistry:  serviceRegistry,
		suspended:        make(map[string]bool),
		stateMetrics:     newMCPServerStateMetrics(otel.Meter(observability.TracerName)),
	}
}

// Close releases the reconciler's metric callback registration. It is called by
// Manager.Stop via the io.Closer type assertion; a reconciler that is never
// registered with a Manager does not need it (the process is exiting).
func (r *MCPServerReconciler) Close() error {
	return r.stateMetrics.close()
}

// WithStatusUpdater sets the status updater for syncing status back to CRDs.
func (r *MCPServerReconciler) WithStatusUpdater(updater StatusUpdater, namespace string) *MCPServerReconciler {
	r.SetStatusUpdater(updater, namespace)
	return r
}

// GetResourceType returns the resource type this reconciler handles.
func (r *MCPServerReconciler) GetResourceType() ResourceType {
	return ResourceTypeMCPServer
}

// ResyncNames implements ResyncLister: the union of all MCPServer definition
// keys and all registered MCPServer service names (both api.MCPServerKey). Including registry-only
// names lets resync heal a lost delete event (service running without a
// definition); definition names heal lost create/update events.
//
// A failed definition list drops only the definition half of the union: the
// registry half still heals lost delete events, and the next resync retries.
func (r *MCPServerReconciler) ResyncNames(ctx context.Context) []string {
	seen := make(map[string]struct{})
	definitions, err := r.mcpServerManager.ListMCPServers(ctx)
	if err != nil {
		logging.Warn("MCPServerReconciler", "Failed to list MCPServer definitions for resync: %v", err)
	}
	for _, info := range definitions {
		seen[info.ServerKey()] = struct{}{}
	}
	for _, svc := range r.serviceRegistry.GetAll() {
		if svc.GetType() == api.TypeMCPServer {
			seen[svc.GetName()] = struct{}{}
		}
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	return names
}

// Reconcile processes a single MCPServer reconciliation request.
//
// A pass that leaves the server in sync asks for nothing further: the next
// pass comes from a change to the definition (change detector), a change of
// the service's runtime state (StateChangeBridge) or the Manager's periodic
// resync, which heals a lost event. Until issue #1285 every successful pass
// also requeued itself after 30 s -- a second, phase-shifted copy of the resync
// that reconciled every server twice per 30 s (and wrote its status twice) for
// as long as muster ran.
func (r *MCPServerReconciler) Reconcile(ctx context.Context, req ReconcileRequest) ReconcileResult {
	// The service of a server outside muster's namespace is registered under
	// "<namespace>/<name>"; the object itself is req.Namespace/req.Name.
	key := r.serviceKey(req)
	logging.Info("MCPServerReconciler", "Reconciling MCPServer: %s", key)

	// Fetch the desired state from the definition source
	mcpServerInfo, err := r.mcpServerManager.GetMCPServer(ctx, key)
	if err != nil {
		// If not found, this might be a delete operation
		if IsNotFoundError(err) {
			return r.reconcileDelete(ctx, req)
		}
		return ReconcileResult{
			Error:   fmt.Errorf("failed to get MCPServer definition: %w", err),
			Requeue: true,
		}
	}

	// Check if service exists
	existingService, exists := r.serviceRegistry.Get(key)

	// A definition this mode must not run never reaches create/update: a stdio
	// CR applied straight through the apiserver bypasses the tool handlers'
	// admission gate, so the reconciler is where it has to fail visibly
	// instead of spawning a subprocess in the muster pod (issue #1067).
	//
	// The same holds for a credential written into the definition, which the
	// CRD's CEL rule refuses at admission only for objects written after it
	// shipped, and for a Secret reference of a server outside muster's
	// namespace that names another namespace than the server's own.
	if rejectErr := r.validateDefinition(ctx, mcpServerInfo); rejectErr != nil {
		result := r.reconcileReject(key, rejectErr, exists)
		r.syncStatus(ctx, key, req.Name, req.Namespace, result.Error, nil)
		r.recordState(ctx, req, mcpServerInfo, result.Error)
		return result
	}

	// A new object under the same key (deleted and created again, the two
	// events merged or one lost) is a delete and a create, not an update:
	// the old object's service goes before anything starts, resumes or
	// suspends it, so nothing of its service or sign-ins is kept, and the
	// new object is reconciled as one without a service.
	if exists && replacedObject(existingService, mcpServerInfo) {
		logging.Info("MCPServerReconciler", "MCPServer %s is a new object (its UID changed); replacing its service", key)
		if err := r.orchestratorAPI.RemoveService(key); err != nil && !IsNotFoundError(err) {
			return ReconcileResult{
				Error:   fmt.Errorf("failed to remove the service of the replaced object: %w", err),
				Requeue: true,
			}
		}
		existingService, exists = nil, false
	}

	var result ReconcileResult
	var processedRestart *time.Time

	if mcpServerInfo.Suspended {
		result = r.reconcileSuspend(key, exists, existingService)
		// A restart requested while suspended is consumed without action:
		// suspension wins. Leaving it pending would fire a surprise restart
		// whenever the server is resumed later.
		if pending := pendingRestart(mcpServerInfo); pending != nil && result.Error == nil {
			logging.Info("MCPServerReconciler", "Ignoring restart request for suspended MCPServer %s", key)
			processedRestart = pending
		}
	} else {
		// attemptedThisPass tracks whether resume/create/update already
		// attempted a start or restart of the service in this pass, whatever
		// the outcome, so a pending restart request is consumed instead of
		// bouncing the service a second time.
		var attemptedThisPass bool
		result, attemptedThisPass = r.reconcileResume(key, exists, existingService)

		if result.Error == nil && result.RequeueAfter == 0 {
			var attempted bool
			if !exists {
				// Service doesn't exist, create it
				result, attempted = r.reconcileCreate(ctx, key, mcpServerInfo)
			} else {
				// Service exists, check if update is needed
				result, attempted = r.reconcileUpdate(ctx, key, mcpServerInfo, existingService)
			}
			attemptedThisPass = attemptedThisPass || attempted
		}

		// A restart request is processed by the first pass that attempts a
		// start or restart of the service, whether the attempt succeeded or
		// not. Recording it only on success fed the reconciler its own state
		// changes: the failed start moved the service starting -> failed, the
		// StateChangeBridge queued a reconcile for each transition, the
		// request was still pending, and the service was restarted again --
		// 131 times in 53 s against an endpoint nothing listened on, throttled
		// only by the debounce, while the service's own backoff said "in 2
		// minutes" (issue #1166). Further attempts are the orchestrator's: the
		// failed start has already scheduled them on the service's reconnect
		// backoff (status.nextRetryAfter).
		if pending := pendingRestart(mcpServerInfo); pending != nil {
			switch {
			case attemptedThisPass:
				logging.Info("MCPServerReconciler", "Consuming restart request for MCPServer %s: a start was attempted in this pass", key)
				processedRestart = pending
			case result.Error == nil && result.RequeueAfter == 0:
				var processed bool
				result, processed = r.reconcileRestart(key, *pending)
				if processed {
					processedRestart = pending
				}
			}
		}
	}

	// Sync status back to CRD after reconciliation
	r.syncStatus(ctx, key, req.Name, req.Namespace, result.Error, processedRestart)
	r.recordState(ctx, req, mcpServerInfo, result.Error)

	return result
}

// syncStatus syncs the current service state to the MCPServer CRD status.
//
// This function implements retry-on-conflict logic to handle optimistic locking
// failures that occur when the CRD is modified between read and update operations.
// The retry logic re-fetches the CRD and re-applies the status on each attempt.
//
// Status sync is a best-effort operation - failures are logged with backoff
// to avoid log spam when a resource continuously fails. Failures are tracked
// in metrics for monitoring.
func (r *MCPServerReconciler) syncStatus(ctx context.Context, key, name, namespace string, reconcileErr error, processedRestart *time.Time) {
	if r.StatusUpdater == nil {
		return
	}

	namespace = r.GetNamespace(namespace)

	// Initialize status sync helper
	helper := NewStatusSyncHelper(ResourceTypeMCPServer, name, "MCPServerReconciler")
	helper.RecordAttempt()

	// Use retry-on-conflict to handle optimistic locking failures.
	// Each retry re-fetches the CRD with the latest resource version
	// and re-applies the status changes.
	var lastErr error
	retryErr := retry.OnError(StatusSyncRetryBackoff, IsConflictError, func() error {
		// Get the current CRD (re-fetch on each attempt to get latest resource version)
		server, err := r.StatusUpdater.GetMCPServer(ctx, name, namespace)
		if err != nil {
			lastErr = err
			return nil // Return nil to exit retry loop (non-retryable)
		}

		// Apply status from current service state
		r.applyStatusFromService(server, key, reconcileErr, processedRestart)

		// Update the CRD status
		if err := r.StatusUpdater.UpdateMCPServerStatus(ctx, server); err != nil {
			lastErr = err
			return err // Return error to trigger retry if it's a conflict
		}
		lastErr = nil
		return nil
	})

	// Handle the result and log on success
	helper.HandleResult(retryErr, lastErr)
	if helper.WasSuccessful(retryErr, lastErr) {
		logging.Debug("MCPServerReconciler", "Synced MCPServer %s status", name)
	}
}

// applyStatusFromService applies the current service state to the MCPServer status.
// This is extracted to allow re-application during retry-on-conflict.
//
// This function sets Status based on infrastructure state, using context-appropriate
// terminology based on server type:
//   - stdio servers: Running, Starting, Stopped, Failed
//   - remote servers: Connected, Connecting, Disconnected, Failed
//
// Status is independent of user session state (which is tracked in Session Registry).
func (r *MCPServerReconciler) applyStatusFromService(server *musterv1alpha1.MCPServer, name string, reconcileErr error, processedRestart *time.Time) {
	// Record the processed restart request so it is not re-processed on the
	// next reconcile (spec-is-desired / status-is-observed, issue #1055).
	// "Processed" means attempted once: a request whose attempt failed is
	// recorded as well, and the failure is observed in state, lastError and
	// the reconnect schedule below rather than in a pending request (#1166).
	if processedRestart != nil {
		t := metav1.NewTime(*processedRestart)
		server.Status.LastRestartedAt = &t
	}

	// Set State based on infrastructure state and server type. State
	// terminology differs based on server type (stdio vs remote).
	server.Status.State = r.observedState(name, server.Spec.Type, reconcileErr)

	// Get the current service state
	service, exists := r.serviceRegistry.Get(name)

	if exists {
		if service.GetLastError() != nil {
			// Sanitize error message to remove sensitive data before CRD exposure
			// Note: Per-user auth errors are tracked in Session Registry, not here
			server.Status.LastError = SanitizeErrorMessage(service.GetLastError().Error())
		} else {
			server.Status.LastError = ""
		}

		// Update LastConnected if service is running/connected
		if api.IsActiveState(service.GetState()) {
			now := metav1.NewTime(time.Now())
			server.Status.LastConnected = &now
		}

		applyRetrySchedule(&server.Status, service.GetServiceData())

	} else if reconcileErr != nil {
		// Sanitize error message to remove sensitive data before CRD exposure
		server.Status.LastError = SanitizeErrorMessage(reconcileErr.Error())
	} else {
		server.Status.LastError = ""
	}

	applyIcon(server, name)

	applyReadyCondition(server, service, exists)
}

// applyIcon writes status.icon: the server's own icon, otherwise the
// built-in icon of the brand whose domain spec.url is on. An icon muster
// learned at a handshake wins and persists: before the first handshake after
// a restart, a stored server icon stays, while a stored brand icon (or none)
// is recomputed from spec.url, so a suspended server or one never connected
// gets it and a URL change updates it.
func applyIcon(server *musterv1alpha1.MCPServer, name string) {
	icon, known := servericon.Lookup(name)
	switch {
	case known && icon != "":
		server.Status.Icon = icon
	case known, server.Status.Icon == "", servericon.IsBrandIcon(server.Status.Icon):
		server.Status.Icon = servericon.BrandIcon(server.Spec.URL)
	}
}

// applyRetrySchedule mirrors the service's reconnect schedule into the CR
// status: how many attempts failed in a row, when the last one was made, the
// HTTP status it got (0 when it got none) and when muster looks again. The
// fields are cleared when the service reports none of them, so a connected
// server carries no stale schedule. Without this, `kubectl get mcpserver`
// showed a server as Failed with the raw error only, and nothing told an
// upstream 504 from a refused connection or said when the next attempt was
// due (issue #1163).
func applyRetrySchedule(status *musterv1alpha1.MCPServerStatus, data map[string]interface{}) {
	status.ConsecutiveFailures, _ = data[api.ServiceDataConsecutiveFailures].(int)
	status.LastFailureHTTPStatus, _ = data[api.ServiceDataLastFailureHTTPStatus].(int)
	status.LastAttempt = metaTimeFromServiceData(data, api.ServiceDataLastAttempt)
	status.NextRetryAfter = metaTimeFromServiceData(data, api.ServiceDataNextRetryAfter)
}

// metaTimeFromServiceData reads a time.Time entry of a service's data as a
// *metav1.Time, nil when absent. Kubernetes times have second granularity, so
// the value is truncated rather than rounded up into the future.
func metaTimeFromServiceData(data map[string]interface{}, key string) *metav1.Time {
	t, ok := data[key].(time.Time)
	if !ok {
		return nil
	}
	mt := metav1.NewTime(t.Truncate(time.Second))
	return &mt
}

// observedState derives the state the reconciler currently sees for one
// MCPServer.
//
// This is the single decision site for status.state: applyStatusFromService
// writes its result to the CRD and recordState reports it as a metric, so the
// alert can never disagree with what `kubectl get mcpserver` shows. It takes
// the server type as an argument rather than reading a CRD object, because the
// metric is also recorded in filesystem mode, where there is no CRD to sync
// status to.
func (r *MCPServerReconciler) observedState(name, serverType string, reconcileErr error) musterv1alpha1.MCPServerStateValue {
	if service, exists := r.serviceRegistry.Get(name); exists {
		return r.determineState(service.GetState(), serverType)
	}

	// Service doesn't exist - use appropriate initial state based on server type.
	// A definition muster refuses to run will never start, so it reads as Failed
	// rather than as a server merely not started yet (issue #1067). Transient
	// reconcile errors keep the stopped / disconnected reading and are retried.
	if reconcileErr != nil && isRefusal(reconcileErr) {
		return musterv1alpha1.MCPServerStateFailed
	}
	if serverType == "streamable-http" || serverType == "sse" {
		return musterv1alpha1.MCPServerStateDisconnected
	}
	return musterv1alpha1.MCPServerStateStopped
}

// recordState publishes the reconciler's view of one MCPServer's state as a
// metric.
//
// Called alongside every syncStatus so the gauge tracks the CRD status field,
// but unconditionally: syncStatus returns early without a StatusUpdater
// (filesystem mode), where the metric is the only external view of state there
// is.
//
// A server carrying api.RegisteredByAnnotation is reported as registered, so
// the alerts can leave out backends a person registered for themselves.
func (r *MCPServerReconciler) recordState(ctx context.Context, req ReconcileRequest, info *api.MCPServerInfo, reconcileErr error) {
	r.stateMetrics.record(ctx, r.metricKey(req), observation{
		state:      r.observedState(r.serviceKey(req), info.Type, reconcileErr),
		registered: info.RegisteredBy != "",
	})
}

// serviceKey returns the key the service of the request's MCPServer is
// registered under (api.MCPServerKey): its name in muster's namespace,
// "<namespace>/<name>" outside it.
func (r *MCPServerReconciler) serviceKey(req ReconcileRequest) string {
	return api.MCPServerKey(req.Namespace, req.Name, r.GetNamespace(""))
}

// metricKey builds the metric identity for a reconcile request, falling back to
// the reconciler's configured namespace so the attribute is never empty (the
// filesystem change detector does not set one).
func (r *MCPServerReconciler) metricKey(req ReconcileRequest) stateKey {
	namespace := req.Namespace
	if namespace == "" {
		namespace = r.Namespace
	}
	return stateKey{name: req.Name, namespace: namespace}
}

// determineState converts service state to MCPServer State using context-appropriate terminology.
//
// For stdio (local process) servers:
//   - Running: Process is running and responding
//   - Starting: Process is being started
//   - Stopped: Process is not running
//   - Failed: Process crashed or cannot be started
//
// For remote (streamable-http, sse) servers:
//   - Connected: TCP connection established and authenticated
//   - Auth Required: Server is reachable but requires authentication (401 response)
//   - Connecting: Attempting to establish connection
//   - Disconnected: Not connected
//   - Failed: Endpoint unreachable
func (r *MCPServerReconciler) determineState(state api.ServiceState, serverType string) musterv1alpha1.MCPServerStateValue {
	isRemote := serverType == "streamable-http" || serverType == "sse"

	switch state {
	case api.StateRunning, api.StateConnected:
		// Infrastructure is working
		if isRemote {
			return musterv1alpha1.MCPServerStateConnected
		}
		return musterv1alpha1.MCPServerStateRunning

	case api.StateAuthRequired:
		// auth_required means the server IS reachable (it returned a 401 response)
		// Per issue #337, expose this as "Auth Required" to give users clear feedback
		// that the server is reachable but needs authentication
		if isRemote {
			return musterv1alpha1.MCPServerStateAuthRequired
		}
		// For stdio servers, auth_required is unlikely but treat as running
		return musterv1alpha1.MCPServerStateRunning

	case api.StateAwaitingSession:
		// The endpoint answered and the server is served per session with
		// the caller's own identity; no session is connected right now.
		if isRemote {
			return musterv1alpha1.MCPServerStateAwaitingSession
		}
		return musterv1alpha1.MCPServerStateRunning

	case api.StateStarting, api.StateWaiting, api.StateRetrying:
		// Transitional states - starting up or retrying
		if isRemote {
			return musterv1alpha1.MCPServerStateConnecting
		}
		return musterv1alpha1.MCPServerStateStarting

	case api.StateStopping:
		// Stopping - treat as still running/connected until fully stopped
		if isRemote {
			return musterv1alpha1.MCPServerStateConnected
		}
		return musterv1alpha1.MCPServerStateRunning

	case api.StateStopped, api.StateUnknown:
		// Not yet started or stopped
		if isRemote {
			return musterv1alpha1.MCPServerStateDisconnected
		}
		return musterv1alpha1.MCPServerStateStopped

	case api.StateDisconnected:
		// Disconnected - different from failed (intentional disconnect vs error)
		if isRemote {
			return musterv1alpha1.MCPServerStateDisconnected
		}
		return musterv1alpha1.MCPServerStateStopped

	case api.StateFailed, api.StateError, api.StateUnreachable:
		// Infrastructure failure
		return musterv1alpha1.MCPServerStateFailed

	default:
		if isRemote {
			return musterv1alpha1.MCPServerStateDisconnected
		}
		return musterv1alpha1.MCPServerStateStopped
	}
}

// pendingRestart returns the spec.restartRequestedAt value if it has not been
// processed yet (differs from status.lastRestartedAt), nil otherwise. A newer
// timestamp therefore restarts again, however the previous request ended.
func pendingRestart(info *api.MCPServerInfo) *time.Time {
	if info.RestartRequestedAt == nil {
		return nil
	}
	if info.LastRestartedAt != nil && info.LastRestartedAt.Equal(*info.RestartRequestedAt) {
		return nil
	}
	return info.RestartRequestedAt
}

func (r *MCPServerReconciler) markSuspended(name string) {
	r.suspendedMu.Lock()
	defer r.suspendedMu.Unlock()
	r.suspended[name] = true
}

func (r *MCPServerReconciler) clearSuspended(name string) {
	r.suspendedMu.Lock()
	defer r.suspendedMu.Unlock()
	delete(r.suspended, name)
}

func (r *MCPServerReconciler) isSuspended(name string) bool {
	r.suspendedMu.Lock()
	defer r.suspendedMu.Unlock()
	return r.suspended[name]
}

// reconcileSuspend drives a server with spec.suspended=true to its stopped
// state and records the suspension so a later spec.suspended=false is
// recognized as a resume. Create/update reconciliation is skipped entirely
// while suspended; config changes are picked up on resume by the following
// reconcile.
//
// A stop settles a local (stdio) service in Stopped and a remote one in
// Disconnected (see Service.Stop), so both read as "already suspended" here
// and the resync ticks that follow are silent for the server. Before, only
// Stopped and Stopping returned early, and a suspended remote server was
// stopped again on every tick: two lifecycle log lines, an MCPServerStopped
// event and a state-change reconcile every 30 s for as long as it stayed
// suspended (issue #1212). Failed, Error and Unreachable are still stopped,
// so suspending a server whose endpoint is down ends its reconnect schedule:
// the orchestrator retries only Failed and Unreachable services, and the stop
// moves it to Disconnected.
func (r *MCPServerReconciler) reconcileSuspend(key string, exists bool, existingService api.ServiceInfo) ReconcileResult {
	// Mark first: even when nothing is running, resume must know this server
	// is held down by suspension rather than by autoStart=false.
	r.markSuspended(key)

	if !exists {
		return ReconcileResult{}
	}

	switch existingService.GetState() {
	case api.StateStopped, api.StateStopping, api.StateDisconnected:
		return ReconcileResult{}
	}

	logging.Info("MCPServerReconciler", "Suspending MCPServer service %s (spec.suspended=true)", key)
	if err := r.orchestratorAPI.StopService(key); err != nil {
		return ReconcileResult{
			Error:   fmt.Errorf("failed to suspend service: %w", err),
			Requeue: true,
		}
	}
	return ReconcileResult{}
}

// reconcileResume starts a service again after its spec.suspended flag went
// back to false. No-op for servers this reconciler never saw suspended, so
// servers stopped through the imperative core_service_stop path (still used
// in filesystem mode) stay stopped. The bool reports whether a start was
// attempted in this pass, whatever its outcome.
//
// The suspension marker is cleared by the attempt, not by its success: a
// resume whose start failed used to keep the marker, so every state change
// of the failed start resumed the service again -- the loop of issue #1166
// in its other form. Once a service is registered, its retries are the
// orchestrator's (reconnect backoff); only when the start failed before
// anything was registered does the marker stay and the requeue retry the
// resume on the queue's own backoff.
func (r *MCPServerReconciler) reconcileResume(key string, exists bool, existingService api.ServiceInfo) (ReconcileResult, bool) {
	if !r.isSuspended(key) {
		return ReconcileResult{}, false
	}

	if exists && !api.IsDownState(existingService.GetState()) {
		if existingService.GetState() == api.StateStopping {
			// The suspend's stop is still completing; clearing the marker now
			// would turn this resume into a silent no-op once the stop lands.
			// Keep the marker and retry shortly.
			logging.Debug("MCPServerReconciler", "Resume of MCPServer %s waiting for in-flight stop to settle", key)
			return ReconcileResult{RequeueAfter: 2 * time.Second}, false
		}
		// Already running or on its way up.
		r.clearSuspended(key)
		return ReconcileResult{}, false
	}

	logging.Info("MCPServerReconciler", "Resuming MCPServer service %s (spec.suspended=false)", key)
	if err := r.orchestratorAPI.StartService(key); err != nil {
		if api.IsAuthRequiredError(err) {
			// Auth Required is a stable state, not a failure (see reconcileCreate).
			// The start was attempted — a pending restart would hit the same wall.
			r.clearSuspended(key)
			return ReconcileResult{}, true
		}
		result := ReconcileResult{
			Error:   fmt.Errorf("failed to resume service: %w", err),
			Requeue: true,
		}
		if !r.isRegistered(key) {
			return result, false
		}
		r.clearSuspended(key)
		r.logFailedAttempt(key, fmt.Sprintf("Resume of MCPServer %s (spec.suspended=false)", key), err)
		return result, true
	}
	r.clearSuspended(key)
	return ReconcileResult{}, true
}

// isRegistered reports whether a service exists for the MCPServer in the
// registry. After a failed StartService this tells whether the orchestrator
// registered the definition (and so owns the retries through the service's
// reconnect backoff) or the failure came before any service existed.
func (r *MCPServerReconciler) isRegistered(name string) bool {
	_, exists := r.serviceRegistry.Get(name)
	return exists
}

// logFailedAttempt records that a start or restart the reconciler attempted
// on behalf of a spec change failed, that the request is processed regardless,
// and where the following attempts come from. It is the one line an operator
// finds for a restart request that did not bring the server back (#1166).
func (r *MCPServerReconciler) logFailedAttempt(name, what string, err error) {
	logging.Warn("MCPServerReconciler", "%s failed: %v; the request is processed, further attempts follow the service's reconnect backoff (%s)",
		what, err, r.retryScheduleHint(name))
}

// retryScheduleHint names the service's next scheduled attempt for a log line.
func (r *MCPServerReconciler) retryScheduleHint(name string) string {
	service, exists := r.serviceRegistry.Get(name)
	if !exists {
		return "no service registered"
	}
	if next, ok := service.GetServiceData()[api.ServiceDataNextRetryAfter].(time.Time); ok {
		return "next attempt at " + next.UTC().Format(time.RFC3339)
	}
	return "no retry scheduled"
}

// reconcileRestart performs the one-shot restart requested via
// spec.restartRequestedAt and reports whether the request counts as
// processed. It does after one attempt, whatever the outcome: the caller then
// mirrors the value into status.lastRestartedAt, and a failed attempt is left
// to the orchestrator's reconnect backoff, which the failed start has already
// scheduled (status.nextRetryAfter). The result still carries the failure, so
// it is reported once; the queue's retries of it find the request processed
// and nothing left to do. Recording the request only on success made every
// state change of the failed start restart the service again (issue #1166).
//
// The request stays pending only when no service could be registered at all:
// then there is no schedule to fall back on, no state-change event can
// re-trigger the pass, and the queue's own backoff retries it.
func (r *MCPServerReconciler) reconcileRestart(key string, requestedAt time.Time) (ReconcileResult, bool) {
	if !r.isRegistered(key) {
		// No service registered (autoStart=false and never started). A restart
		// request is an explicit "make it run now" — the CR-driven
		// core_service_start writes it for exactly this case (issue #1057) —
		// so start the service; StartService registers definitions lazily
		// (issue #680).
		logging.Info("MCPServerReconciler", "Starting unregistered MCPServer service %s (restartRequestedAt=%s)", key, requestedAt.Format(time.RFC3339))
		if err := r.orchestratorAPI.StartService(key); err != nil {
			if api.IsAuthRequiredError(err) {
				logging.Info("MCPServerReconciler", "MCPServer %s requires authentication after requested start", key)
				return ReconcileResult{}, true
			}
			result := ReconcileResult{
				Error:   fmt.Errorf("failed to start service for restart request: %w", err),
				Requeue: true,
			}
			if !r.isRegistered(key) {
				logging.Warn("MCPServerReconciler", "Start of MCPServer %s requested at %s failed before a service was registered: %v; the request stays pending and is retried on the reconcile backoff",
					key, requestedAt.Format(time.RFC3339), err)
				return result, false
			}
			r.logFailedAttempt(key, fmt.Sprintf("Start of MCPServer %s requested at %s", key, requestedAt.Format(time.RFC3339)), err)
			return result, true
		}
		return ReconcileResult{}, true
	}

	logging.Info("MCPServerReconciler", "Restarting MCPServer service %s (restartRequestedAt=%s)", key, requestedAt.Format(time.RFC3339))
	if err := r.orchestratorAPI.RestartService(key); err != nil {
		if api.IsAuthRequiredError(err) {
			logging.Info("MCPServerReconciler", "MCPServer %s requires authentication after requested restart", key)
			return ReconcileResult{}, true
		}
		r.logFailedAttempt(key, fmt.Sprintf("Restart of MCPServer %s requested at %s", key, requestedAt.Format(time.RFC3339)), err)
		return ReconcileResult{
			Error:   fmt.Errorf("failed to restart service: %w", err),
			Requeue: true,
		}, true
	}
	return ReconcileResult{}, true
}

// isKubernetesMode reports whether muster is running against an apiserver.
// The status updater is the MusterClient itself in both modes, so it carries
// the same signal the tool handlers gate on. A reconciler wired without one
// (tests, filesystem-only setups) is treated as filesystem mode.
func (r *MCPServerReconciler) isKubernetesMode() bool {
	return r.StatusUpdater != nil && r.StatusUpdater.IsKubernetesMode()
}

// validateDefinition reports a definition muster refuses to run: a stdio
// server in Kubernetes mode (ValidateStdioAllowed), a credential written into
// the definition (ValidateNoInlineCredential), an identity setting outside
// muster's namespace (ValidateServerNamespace), a server outside it whose
// exposed names a server of muster's namespace, or of a platform namespace,
// takes (ValidateNotShadowed),
// or a Secret reference of a server outside
// muster's namespace that names another namespace than the server's own
// (ValidateSecretNamespaces). r.Namespace is muster's namespace.
func (r *MCPServerReconciler) validateDefinition(ctx context.Context, info *api.MCPServerInfo) error {
	if err := api.ValidateStdioAllowed(info.Type, r.isKubernetesMode()); err != nil {
		return err
	}
	if err := api.ValidateNoInlineCredential(info.Type, info.URL, info.Headers, info.Env, r.isKubernetesMode()); err != nil {
		return err
	}
	// Filesystem mode has no namespaces: its store gives every definition
	// "default", whatever muster's namespace is.
	serverNamespace := ""
	if r.isKubernetesMode() {
		serverNamespace = info.Namespace
	}
	if err := api.ValidateServerNamespace(serverNamespace, r.Namespace, info.Family, info.Auth); err != nil {
		return err
	}
	if err := api.ValidateNotShadowed(ctx, serverNamespace, info.Name, info.ToolPrefix, r.Namespace, r.mcpServerManager.ListMCPServers); err != nil {
		return err
	}
	return api.ValidateSecretNamespaces(serverNamespace, r.Namespace, info.Auth)
}

// isRefusal reports an error of validateDefinition: a definition muster
// refuses to run, which reads as Failed rather than as not started yet.
func isRefusal(err error) bool {
	return errors.Is(err, api.ErrStdioNotAllowedInKubernetesMode) ||
		errors.Is(err, api.ErrCredentialInDefinition) ||
		errors.Is(err, api.ErrSecretOutsideNamespace) ||
		errors.Is(err, api.ErrShadowedServer) ||
		errors.Is(err, api.ErrIdentityOutsideNamespace)
}

// reconcileReject refuses a definition muster must not run in the current mode.
//
// Any service left over from an earlier muster version is torn down first, so
// the subprocess does not survive the upgrade that introduced the rejection.
// The error is returned for the CRD status; no requeue is requested because the
// rejection is terminal until the spec changes, which triggers a fresh
// reconcile on its own.
func (r *MCPServerReconciler) reconcileReject(key string, rejectErr error, exists bool) ReconcileResult {
	logging.Warn("MCPServerReconciler", "Refusing MCPServer %s: %v", key, rejectErr)

	if exists {
		if err := r.orchestratorAPI.RemoveService(key); err != nil && !IsNotFoundError(err) {
			logging.Error("MCPServerReconciler", err, "Failed to remove refused MCPServer service %s", key)
		}
	}

	return ReconcileResult{Error: rejectErr}
}

// reconcileCreate handles creating a new MCPServer service. The bool reports
// whether a start was attempted in this pass, whatever its outcome: a failed
// start registered the service, whose reconnect backoff owns the retries, so
// a pending restart request is consumed rather than attempted on top (#1166).
func (r *MCPServerReconciler) reconcileCreate(ctx context.Context, key string, info *api.MCPServerInfo) (ReconcileResult, bool) {
	logging.Info("MCPServerReconciler", "Creating MCPServer service: %s", key)

	// Only create if AutoStart is enabled
	if !info.AutoStart {
		logging.Debug("MCPServerReconciler", "Skipping MCPServer %s: AutoStart=false", key)
		return ReconcileResult{}, false
	}

	// Start the service via orchestrator
	if err := r.orchestratorAPI.StartService(key); err != nil {
		// Auth Required is a stable state, not a failure. The service is registered
		// and will be activated via SSO when a user authenticates.
		if api.IsAuthRequiredError(err) {
			logging.Info("MCPServerReconciler", "MCPServer %s requires authentication (Auth Required)", key)
			return ReconcileResult{}, true
		}
		logging.Debug("MCPServerReconciler", "Failed to start service %s: %v", key, err)
		return ReconcileResult{
			Error:   fmt.Errorf("failed to start service: %w", err),
			Requeue: true,
		}, r.isRegistered(key)
	}

	logging.Info("MCPServerReconciler", "Successfully created MCPServer service: %s", key)
	return ReconcileResult{}, true
}

// reconcileUpdate handles updating an existing MCPServer service. The bool
// reports whether a restart was attempted in this pass, whatever its outcome
// (see reconcileCreate).
func (r *MCPServerReconciler) reconcileUpdate(ctx context.Context, key string, info *api.MCPServerInfo, existingService api.ServiceInfo) (ReconcileResult, bool) {
	logging.Debug("MCPServerReconciler", "Checking MCPServer service for updates: %s", key)

	newConfig := infoToMCPServer(info)

	configurableService, ok := existingService.(api.ConfigurableService)
	if !ok {
		logging.Debug("MCPServerReconciler", "Service %s does not implement ConfigurableService, skipping update", key)
		return ReconcileResult{}, false
	}

	if !configurableService.ConfigurationChanged(newConfig) {
		logging.Debug("MCPServerReconciler", "MCPServer %s is up to date", key)
		return ReconcileResult{}, false
	}

	logging.Info("MCPServerReconciler", "MCPServer %s configuration changed, updating and restarting", key)

	if err := configurableService.UpdateConfiguration(newConfig); err != nil {
		return ReconcileResult{
			Error:   fmt.Errorf("failed to update service configuration: %w", err),
			Requeue: true,
		}, false
	}
	logging.Debug("MCPServerReconciler", "Updated configuration for MCPServer %s", key)

	if err := r.orchestratorAPI.RestartService(key); err != nil {
		if api.IsAuthRequiredError(err) {
			logging.Info("MCPServerReconciler", "MCPServer %s requires authentication after config update", key)
			return ReconcileResult{}, true
		}
		return ReconcileResult{
			Error:   fmt.Errorf("failed to restart service: %w", err),
			Requeue: true,
		}, true
	}

	logging.Info("MCPServerReconciler", "Successfully updated MCPServer service: %s", key)
	return ReconcileResult{}, true
}

// replacedObject reports whether the service runs for another object than
// the definition: both carry a UID and they differ.
func replacedObject(service api.ServiceInfo, info *api.MCPServerInfo) bool {
	running, _ := service.GetServiceData()[api.ServiceDataUID].(string)
	return running != "" && info.UID != "" && running != info.UID
}

// infoToMCPServer converts an MCPServerInfo (API/reconciler view) to an MCPServer
// (service-layer configuration struct).
func infoToMCPServer(info *api.MCPServerInfo) *api.MCPServer {
	return info.ToMCPServer()
}

// reconcileDelete handles deleting an MCPServer service.
func (r *MCPServerReconciler) reconcileDelete(ctx context.Context, req ReconcileRequest) ReconcileResult {
	key := r.serviceKey(req)
	logging.Info("MCPServerReconciler", "Deleting MCPServer service: %s", key)

	r.clearSuspended(key)

	// Stop reporting state for a resource that no longer exists, so a Failed
	// server that is deleted rather than fixed does not keep an alert firing.
	// Done before the early returns below: every path out of here means the
	// definition is gone.
	r.stateMetrics.forget(r.metricKey(req))
	servericon.Forget(key)

	// Check if service exists
	_, exists := r.serviceRegistry.Get(key)
	if !exists {
		logging.Debug("MCPServerReconciler", "MCPServer service %s already deleted", key)
		return ReconcileResult{}
	}

	// Stop the service and remove it from the registry, so a later re-create
	// with the same name is reconciled as a fresh service instead of matching
	// the stale registry entry (which would leave it stopped forever).
	if err := r.orchestratorAPI.RemoveService(key); err != nil {
		// If service not found, it's already removed
		if IsNotFoundError(err) {
			return ReconcileResult{}
		}
		return ReconcileResult{
			Error:   fmt.Errorf("failed to remove service: %w", err),
			Requeue: true,
		}
	}

	logging.Info("MCPServerReconciler", "Successfully deleted MCPServer service: %s", key)
	return ReconcileResult{}
}
