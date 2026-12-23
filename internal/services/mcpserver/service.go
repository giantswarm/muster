package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/clock"
	"github.com/giantswarm/muster/v5/internal/config"
	"github.com/giantswarm/muster/v5/internal/events"
	"github.com/giantswarm/muster/v5/internal/mcpserver"
	"github.com/giantswarm/muster/v5/internal/servericon"
	"github.com/giantswarm/muster/v5/internal/services"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// DefaultRemoteTimeout is the default spec.timeout in seconds, the budget of every
// operation on a server of any type.
// This value must be kept in sync with the kubebuilder:default annotation in MCPServerSpec.Timeout
// (see pkg/apis/muster/v1alpha1/mcpserver_types.go).
const DefaultRemoteTimeout = int(mcpserver.DefaultTimeout / time.Second)

// UnreachableThreshold is the number of consecutive failures before marking a server as unreachable.
const UnreachableThreshold = 3

// BackoffMultiplier is the factor by which the reconnect backoff grows on each
// consecutive failure.
const BackoffMultiplier = 2.0

// InitialBackoff is the initial retry interval after the first connection
// failure. Overridable via MUSTER_MCPSERVER_INITIAL_BACKOFF (a Go duration,
// e.g. "1s") so the integration test harness can recover from transient
// connect failures without waiting out production backoff.
var InitialBackoff = config.DurationFromEnv("MUSTER_MCPSERVER_INITIAL_BACKOFF", 30*time.Second)

// MaxBackoff caps the reconnect backoff of a remote server. The schedule
// doubles from InitialBackoff on every consecutive failure and stops growing
// here, so once the upstream heals the server is retried within this bound
// plus the orchestrator's retry tick, however long the outage lasted. The
// former 30 minute cap let a 504 window of a few minutes hide a recovery for
// another 4.5, then 8.5, then 16.5 minutes (issue #1163). Overridable via
// MUSTER_MCPSERVER_MAX_BACKOFF (a Go duration); a value below InitialBackoff
// makes every retry wait exactly that long.
var MaxBackoff = config.DurationFromEnv("MUSTER_MCPSERVER_MAX_BACKOFF", 2*time.Minute)

// httpStatusPattern finds the HTTP status code in the error text of a failed
// initialize. The transports report it as "request failed with status 504"
// (streamable-http), "unexpected status code: 504" (SSE) or "server returned
// 401 Unauthorized" (muster's auth detection); none of them exposes it as a
// typed error, so the text is the only place it survives to.
var httpStatusPattern = regexp.MustCompile(`(?i)\b(?:status(?: code)?:?|returned)\s+([1-5]\d{2})\b`)

// RestartGracePeriod is the pause between stop and start during a restart.
// This allows time for:
// - Subprocess cleanup and port release for stdio servers
// - Connection draining for remote HTTP/SSE servers
// - Upstream load balancers to detect the disconnect
const RestartGracePeriod = 200 * time.Millisecond

// The session catalogue cache tells a server that went down and came back
// from one that never changed by this count (api.StateVersioned).
var _ interface{ StateVersion() uint64 } = (*Service)(nil)

// Service implements the Service interface for MCP server management
// The MCP client now handles both process management AND MCP communication
type Service struct {
	*services.BaseService
	definition *api.MCPServer
	// connected is the initialized MCP client (it manages the process and the
	// MCP communication), nil while none is. It is published once the connect
	// completed, so readers never wait for clientInitMutex, which serializes
	// connects and closes and is held across the network connect.
	connected       atomic.Pointer[connectedClient]
	clientInitMutex sync.Mutex

	// Connection failure tracking for exponential backoff.
	// These fields are protected by failureMutex for thread-safe access.
	failureMutex        sync.RWMutex
	consecutiveFailures int        // Number of consecutive connection failures
	lastAttempt         *time.Time // When the last connection attempt was made (preserved after success for diagnostics)
	nextRetryAfter      *time.Time // When the next retry should be attempted (cleared on success)
	// retryBackoff is the wait the current nextRetryAfter was computed from,
	// kept so events and status can name the schedule exactly.
	retryBackoff time.Duration
	// lastFailureHTTPStatus is the HTTP status the endpoint answered the most
	// recent failed attempt with; 0 when the attempt got no HTTP response at
	// all (connection refused, DNS, timeout). Distinguishes an upstream that
	// answers 504 from an endpoint nothing listens on (issue #1163).
	lastFailureHTTPStatus int

	// onAuthRequired runs synchronously before the StateAuthRequired transition.
	// Immutable after construction; set via WithAuthRequiredHook.
	onAuthRequired func(definition *api.MCPServer, authErr *mcpserver.AuthRequiredError)

	// kubernetesMode mirrors the MusterClient's mode. It exists so the layer
	// that actually spawns the subprocess can refuse a stdio definition
	// (issue #1067) instead of trusting the gates upstream of it. Immutable
	// after construction; set via WithKubernetesMode.
	kubernetesMode bool

	// reconnectAfterProbe is set when failed health probes closed a connected
	// server's client and put it on the reconnect schedule, and cleared by the
	// next attempt that reaches the endpoint. While set, a start that fails
	// with any error is scheduled again: the server was serving before the
	// probes failed, so whatever the endpoint answers during the outage -- a
	// 404 from a route being reprogrammed, an HTML login page -- is expected
	// to pass. Protected by failureMutex.
	reconnectAfterProbe bool

	// healthEventMutex guards the health-probe bookkeeping. healthCheckFailures
	// counts failed probes in a row; the server is failed at
	// HealthCheckFailureThreshold. healthEventUnhealthy gates emission of
	// MCPServerHealthCheckFailed to the healthy->unhealthy transition so the
	// health-check loop does not re-emit the same event every poll.
	healthEventMutex     sync.Mutex
	healthCheckFailures  int
	healthEventUnhealthy bool

	// sessionAuth is what a server served per session knows about its
	// callers' token exchanges (see session_auth.go). Protected by
	// sessionAuthMutex.
	sessionAuthMutex sync.Mutex
	sessionAuth      sessionAuthState

	// startInFlight is the start attempt running now, nil while none is,
	// stopsInFlight the number of Stops in progress, and removed whether
	// Remove ran (see start_attempt.go). All protected by startMutex. lifecycleMutex is held
	// by a start attempt and by a stop, so the two never interleave.
	startMutex     sync.Mutex
	startInFlight  *startAttempt
	stopsInFlight  int
	removed        bool
	lifecycleMutex sync.Mutex
}

// HealthCheckFailureThreshold is the number of consecutive failed health
// probes after which a connected server's client is closed and the server is
// handed to the reconnect schedule. One failed ping -- a slow backend, a probe
// that hit a rollout -- must not cost the server its tools; three in a row
// (90 s at the production interval) mean the connection is dead.
const HealthCheckFailureThreshold = 3

// Option configures a Service at construction time.
type Option func(*Service)

// WithAuthRequiredHook registers a function that Start calls synchronously when it
// encounters a 401, before UpdateState(StateAuthRequired) publishes the state-change
// event. Work done inside the hook (e.g. registering the server in the aggregator)
// is therefore visible to all subscribers before the event reaches them.
//
// The hook receives the service's current definition rather than a creation-time
// snapshot, so registrations reflect configuration updates applied before a restart.
func WithAuthRequiredHook(fn func(*api.MCPServer, *mcpserver.AuthRequiredError)) Option {
	return func(s *Service) {
		s.onAuthRequired = fn
	}
}

// WithKubernetesMode tells the service whether muster runs against an
// apiserver. In Kubernetes mode a stdio definition is refused rather than
// started, because its subprocess would run inside the muster pod under
// muster's ServiceAccount (issue #1067).
func WithKubernetesMode(kubernetesMode bool) Option {
	return func(s *Service) {
		s.kubernetesMode = kubernetesMode
	}
}

// NewService creates a new MCP server service
func NewService(definition *api.MCPServer, opts ...Option) (*Service, error) {
	baseService := services.NewBaseService(definition.Name, services.TypeMCPServer, []string{})

	service := &Service{
		BaseService: baseService,
		definition:  definition,
	}

	for _, opt := range opts {
		opt(service)
	}
	service.warnIfTimeoutClamped()

	return service, nil
}

// Start starts the MCP server service by creating and initializing the MCP client
// The client handles both process startup and MCP protocol initialization
//
// If the server requires OAuth authentication, this method will return an
// AuthRequiredError containing the OAuth information. The caller should handle
// this by registering the server in auth_required state with a synthetic tool.
//
// For remote servers, this method tracks consecutive connection failures and
// transitions to StateUnreachable after UnreachableThreshold failures.
func (s *Service) Start(ctx context.Context) error {
	return s.runStart(ctx, s.start)
}

// start is one start attempt. connectCtx bounds the backend connect only; a
// Stop cancels it with services.ErrStopRequested.
func (s *Service) start(ctx, connectCtx context.Context) error {
	if s.IsRunning() {
		return fmt.Errorf("service %s is already running", s.GetName())
	}

	// Record attempt time (thread-safe)
	now := clock.Now()
	s.failureMutex.Lock()
	s.lastAttempt = &now
	s.failureMutex.Unlock()

	// A start is an explicit reset of a token exchange failure recorded by
	// the aggregator: an operator's restart means "look again", and a retry
	// re-verifies what it can (the endpoint, the credentials Secret).
	s.clearSessionAuthFailure()

	s.UpdateState(services.StateStarting, services.HealthUnknown, nil)
	s.LogInfo("Starting MCP server service")

	// Generate starting event
	s.generateEvent(events.ReasonMCPServerStarting, events.EventData{})

	// A server for an organization's principal answers no request without a
	// caller's credential, initialize and tools/list included, so muster
	// never connects to it anonymously: no probe, no listing. It is connected
	// on the principal's session with the principal's token and, with
	// grantApp, on the session of each person who sees it with their grant of
	// that provider App (Awaiting Session until then). Its URL must be one
	// the platform lists for its audience
	// (aggregator.oauth.server.principalAudiences) and, with grantApp, for
	// that App (aggregator.providerApps[].serverURLs): otherwise it is Failed
	// with the refusal, and muster obtains no token and reads no grant for
	// it.
	if s.isRemoteServer() && s.definition.Auth.ServesOrganizationPrincipal() {
		if err := api.PrincipalAudienceRefusal(s.definition.Auth.PrincipalAudience, s.definition.URL); err != nil {
			return s.failStart(err)
		}
		if s.definition.Auth.ReachesPeopleWithGrant() {
			if err := api.GrantAppRefusal(s.definition.Auth.GrantApp, s.definition.URL); err != nil {
				return s.failStart(err)
			}
		}
		authErr := &mcpserver.AuthRequiredError{
			URL: s.definition.URL,
			Err: fmt.Errorf("server %s is connected on the session of each caller it serves, with that caller's own credential", s.GetName()),
		}
		s.enterAwaitingSession(authErr)
		return authErr
	}

	// Create and initialize the MCP client (this starts the process AND establishes MCP communication)
	if err := s.createAndInitializeClient(connectCtx); err != nil {
		// A Stop cancelled the connect: the state is the Stop's to settle,
		// and the cancelled connect is neither a failure nor a 401.
		if stopErr := s.stopRequested(connectCtx); stopErr != nil {
			return stopErr
		}
		// Check if this is an auth required error - this is a special case
		// where the server exists but needs OAuth before it can connect.
		//
		// A machine identity is excluded: its credential is muster's own, so
		// there is no user to send to a login flow and a 401 means the signing
		// configuration or the assumed role is wrong. Classifying that here,
		// where the error is first seen, keeps the CR status, the aggregator
		// registry and the event stream from disagreeing about whether the
		// server is waiting for a user. It falls through to the failure
		// handling below instead.
		//
		// A shared credential (spec.headersFrom) is excluded for the same
		// reason: the 401 refuses the credential muster sent.
		if authErr, ok := err.(*mcpserver.AuthRequiredError); ok {
			if header := s.definition.SharedCredentialHeader(); header != "" {
				err = &sharedCredentialRefusedError{header: header, authErr: authErr}
			} else if !s.definition.Auth.CanAuthenticateInteractively() {
				s.LogWarn("Server answered 401, but auth type %q has no interactive login: "+
					"treating it as a connection failure. Check the signing region, the assumed role and its policy",
					s.definition.Auth.Type)
				// The returned error must classify the same way: wrapped as it
				// was, api.IsAuthRequiredError still matched it and the
				// orchestrator's retry and the reconciler took the failure for
				// a server awaiting a sign-in (issue #1265).
				err = &machineIdentityUnauthorizedError{authErr: authErr}
			} else if pinErr := s.refusedPinSecret(ctx); pinErr != nil {
				// The pin's client Secret is refused: no sign-in can work,
				// so the refusal is the server's status, not Auth Required.
				err = pinErr
			} else if conflictErr := s.conflictingAuthorizationServer(); conflictErr != nil {
				// Another MCPServer's description is pinned under the
				// issuer: no sign-in for this one works either.
				err = conflictErr
			} else if s.isRemoteServer() && s.definition.Auth.UsesSessionAuth() {
				// The 401 proves the endpoint is up. A server reached with the
				// caller's identity has nothing to connect until a session
				// uses it, and no login to send anyone to: Awaiting Session,
				// once the exchange credentials it needs are verified.
				return s.settleSessionAuth(ctx, authErr)
			} else {
				// Auth errors should not count as connectivity failures
				// Use StateAuthRequired to indicate the server IS reachable but needs authentication.
				// This maps to CRD state "Auth Required" per issue #337 - a 401 response proves
				// the server is reachable at the network level, but authentication is needed.
				s.enterAuthRequired(authErr)
				// Return the auth error for the caller to handle
				return authErr
			}
		}

		return s.failStart(err)
	}

	// A server whose configuration pins an authorization server for a
	// person's sign-in is not usable with the token-less probe client either,
	// even when the backend lists its tools anonymously and refuses only the
	// calls: Auth Required, exactly as after a 401. Decided before the reset
	// below, as on the 401 path: a pin refusal or issuer conflict must keep
	// the backoff of the attempts before it, and enterAuthRequired clears it
	// once a sign-in can work.
	if s.isRemoteServer() && s.definition.Auth.RequiresUserSignIn() {
		return s.discardAnonymousSignInProbe(ctx)
	}

	// Success - reset consecutive failure tracking (thread-safe)
	s.resetFailureTracking()
	s.resetHealthCheckEventGate()

	// A server reached with the caller's identity (forwardToken or
	// tokenExchange) is served per session, and the client the probe just
	// opened carries no user token. Whether the backend accepted that
	// anonymous initialize says nothing about how the server must be used:
	// during a rollover from an anonymous to an OAuth-protected release the
	// old pod still answers, and keeping this client would register the
	// server globally, hand every session the token-less client and have it
	// fail with 401 once the protected pod takes over (issue #1135). The
	// probe still proved reachability, so this is Awaiting Session, not Failed.
	if s.isRemoteServer() && s.definition.Auth.UsesSessionAuth() {
		return s.discardAnonymousProbe(ctx)
	}

	// Use appropriate state based on server type:
	// - Remote servers (streamable-http, sse): "connected" is more intuitive
	// - Local servers (stdio): "running" describes the process state
	if s.isRemoteServer() {
		s.UpdateState(services.StateConnected, services.HealthHealthy, nil)
		s.LogInfo("MCP server connected successfully")
	} else {
		s.UpdateState(services.StateRunning, services.HealthHealthy, nil)
		s.LogInfo("MCP server started successfully")
	}

	// Generate success event
	s.generateEvent(events.ReasonMCPServerStarted, events.EventData{})

	return nil
}

// failStart settles a start attempt that did not reach a usable server:
// the endpoint did not answer the initialize, answered with a status that is
// not a 401, or -- for a server served per session through token exchange --
// answered but its client credentials Secret cannot be loaded -- or the
// Secret of a spec.headersFrom entry cannot be read. A transient
// failure of a remote server is put on the reconnect schedule; anything else
// is Failed until a restart.
func (s *Service) failStart(err error) error {
	// Track consecutive failures for remote servers (transient errors only,
	// or any error while reconnecting after failed health probes)
	if s.isRemoteServer() && (s.isTransientConnectivityError(err) || s.isReconnectingAfterProbe()) {
		credentials := api.ClassifyTokenExchangeError(err) == api.TokenExchangeFailureCredentials
		var headerSecretErr *mcpserver.HeaderSecretError
		headerSecret := errors.As(err, &headerSecretErr)
		var pinErr *pinSecretError
		pinSecret := errors.As(err, &pinErr)
		conflict := errors.Is(err, api.ErrAuthorizationServerConflict)
		var unavailableErr *api.TokenEndpointUnavailableError
		tokenEndpoint := errors.As(err, &unavailableErr)
		var refusedCredentialErr *sharedCredentialRefusedError
		credentialRefused := errors.As(err, &refusedCredentialErr)
		retryAfter := retryAfterFromError(err)

		s.failureMutex.Lock()
		s.consecutiveFailures++
		s.lastFailureHTTPStatus = httpStatusFromError(err)
		s.calculateNextRetryTimeLocked(retryAfter)
		failures := s.consecutiveFailures
		outcome := s.httpOutcomeLocked()
		switch {
		case credentials, headerSecret, pinSecret:
			outcome = "credentials Secret unavailable"
		case conflict:
			outcome = "authorization server described differently"
		case tokenEndpoint:
			outcome = s.tokenEndpointOutcomeLocked()
		}
		schedule := s.retryScheduleLocked(outcome)
		s.failureMutex.Unlock()

		s.LogWarn("Connection failure #%d for MCP server %s: %v (%s)",
			failures, s.GetName(), err, schedule)

		// Transition to unreachable state after threshold failures. The
		// event names the HTTP status and the scheduled retry so an
		// operator can tell an upstream 504 from a refused connection, and
		// see when muster looks again, without the logs (issue #1163). A
		// missing credentials Secret or a token endpoint that does not answer
		// is not the MCP endpoint's fault, and an endpoint that refuses the
		// shared credential is up: the server stays Failed, on the same
		// schedule, and never reads unreachable.
		if failures >= UnreachableThreshold && !credentials && !headerSecret && !pinSecret && !conflict && !tokenEndpoint && !credentialRefused {
			s.UpdateState(services.StateUnreachable, services.HealthUnknown, err)
			s.generateEvent(events.ReasonMCPServerFailed, events.EventData{
				Error: fmt.Sprintf("server unreachable after %d consecutive failures (%s): %s", failures, schedule, err.Error()),
			})
			return fmt.Errorf("server unreachable after %d consecutive failures: %w", failures, err)
		}

		s.UpdateState(services.StateFailed, services.HealthUnhealthy, err)
		switch {
		case credentials:
			s.generateEvent(events.ReasonMCPServerFailed, events.EventData{
				Error: fmt.Sprintf("token exchange fails for every caller until the credentials Secret exists (%s): %s", schedule, err.Error()),
			})
		case headerSecret:
			s.generateEvent(events.ReasonMCPServerFailed, events.EventData{
				Error: fmt.Sprintf("the server cannot connect until its headersFrom Secret exists (%s): %s", schedule, err.Error()),
			})
		case pinSecret:
			s.generateEvent(events.ReasonMCPServerFailed, events.EventData{
				Error: fmt.Sprintf("no sign-in works until its authorizationServer client Secret is bound to it (%s): %s", schedule, err.Error()),
			})
		case conflict:
			s.generateEvent(events.ReasonMCPServerFailed, events.EventData{
				Error: fmt.Sprintf("no sign-in works while another MCPServer describes its authorization server differently (%s): %s", schedule, err.Error()),
			})
		case credentialRefused:
			s.generateEvent(events.ReasonMCPServerFailed, events.EventData{
				Error: fmt.Sprintf("the server cannot connect until its shared credential is replaced (%s): %s", schedule, err.Error()),
			})
		case tokenEndpoint:
			s.generateEvent(events.ReasonMCPServerFailed, events.EventData{
				Error: fmt.Sprintf("token exchange fails for every caller until the token endpoint answers (%s): %s", schedule, err.Error()),
			})
		default:
			s.generateEvent(events.ReasonMCPServerFailed, events.EventData{
				Error: fmt.Sprintf("connection failure %d of %d before unreachable (%s): %s", failures, UnreachableThreshold, schedule, err.Error()),
			})
		}
		return fmt.Errorf("failed to start MCP server: %w", err)
	}

	s.UpdateState(services.StateFailed, services.HealthUnhealthy, err)
	// Generate failure event
	s.generateEvent(events.ReasonMCPServerFailed, events.EventData{
		Error: err.Error(),
	})
	return fmt.Errorf("failed to start MCP server: %w", err)
}

// enterAuthRequired runs the auth-required hook and publishes the
// StateAuthRequired transition, in that order, so that the aggregator's
// pending-auth registration exists before any subscriber sees the event.
func (s *Service) enterAuthRequired(authErr *mcpserver.AuthRequiredError) {
	// A 401 proves the endpoint is reachable again: the reconnect schedule
	// from the outage before it must not linger in the status next to
	// "Auth Required".
	s.resetFailureTracking()
	if s.onAuthRequired != nil {
		s.onAuthRequired(s.definition, authErr)
	}
	s.UpdateState(services.StateAuthRequired, services.HealthUnknown, nil)
	s.LogInfo("MCP server requires authentication")
	// Generate auth required event
	s.generateEvent(events.ReasonMCPServerAuthRequired, events.EventData{
		Error: "authentication required",
	})
}

// resetFailureTracking clears the reconnect schedule after an attempt that
// reached the endpoint (a successful initialize or a 401). lastAttempt is
// intentionally preserved for diagnostics.
func (s *Service) resetFailureTracking() {
	s.failureMutex.Lock()
	s.consecutiveFailures = 0
	s.nextRetryAfter = nil
	s.retryBackoff = 0
	s.lastFailureHTTPStatus = 0
	s.reconnectAfterProbe = false
	s.failureMutex.Unlock()
	s.clearSessionAuthFailure()
}

// isReconnectingAfterProbe reports whether the current start attempt follows a
// health-probe failure, see reconnectAfterProbe.
func (s *Service) isReconnectingAfterProbe() bool {
	s.failureMutex.RLock()
	defer s.failureMutex.RUnlock()
	return s.reconnectAfterProbe
}

// discardAnonymousProbe closes the client Start opened without a user token
// and settles a session-auth server in Awaiting Session, exactly as a 401
// from the backend would have. The synthesized AuthRequiredError carries no
// challenge: per-session connections forward the caller's token to the
// server URL and need none, and core_auth_login rediscovers resource metadata
// when it is missing.
func (s *Service) discardAnonymousProbe(ctx context.Context) error {
	s.LogInfo("MCP server accepted an anonymous connection but is configured for session-level auth " +
		"(forwardToken or tokenExchange): discarding the shared client, tools are served per session")
	if err := s.closeClient(); err != nil {
		s.LogWarn("Error closing anonymous probe client: %v", err)
	}
	authErr := &mcpserver.AuthRequiredError{
		URL: s.definition.URL,
		Err: fmt.Errorf("server %s is configured for session-level authentication and is connected per session", s.GetName()),
	}
	return s.settleSessionAuth(ctx, authErr)
}

// Stop stops the MCP server service by closing the MCP client
// The client handles both MCP protocol cleanup and process termination
//
// A start attempt in flight has its connect cancelled and is waited for; the
// stop then closes whatever client it opened.
func (s *Service) Stop(ctx context.Context) error {
	unlock, err := s.lockForStop(ctx, false)
	if err != nil {
		return err
	}
	defer unlock()
	s.stop()
	return nil
}

// stop closes the client and settles the stopped state. The caller holds
// lifecycleMutex.
func (s *Service) stop() {
	currentState := s.GetState()

	// Already stopped: nothing to do and nothing to announce. A remote
	// server's stop settles in Disconnected (see stoppedState), so a remote
	// server that is Disconnected is as stopped as a local one that is
	// Stopped. The reconciler's suspend path used to reach this method on
	// every resync tick for such a server, and the branch below re-emitted
	// MCPServerStopped each time (issue #1212).
	if currentState == services.StateStopped || currentState == s.stoppedState() {
		s.LogDebug("Service %s is already stopped (%s)", s.GetName(), currentState)
		return
	}

	// Not running/connected and not failed: nothing to stop, the service
	// only settles in its stopped state.
	if currentState != services.StateRunning && currentState != services.StateConnected && currentState != services.StateFailed {
		s.LogDebug("Service %s is not in a stoppable state (%s), transitioning to %s", s.GetName(), currentState, s.stoppedState())
		s.UpdateState(s.stoppedState(), services.HealthUnknown, nil)
		// Generate stopped event for state transition
		s.generateEvent(events.ReasonMCPServerStopped, events.EventData{})
		return
	}

	s.UpdateState(services.StateStopping, s.GetHealth(), nil)
	s.LogInfo("Stopping MCP server service")

	// Close the MCP client (this stops the process AND closes MCP communication)
	if err := s.closeClient(); err != nil {
		s.LogWarn("Error during client cleanup: %v", err)
		// Still transition to stopped state for graceful shutdown
	}
	s.resetHealthCheckEventGate()

	s.UpdateState(s.stoppedState(), services.HealthUnknown, nil)
	if s.isRemoteServer() {
		s.LogInfo("MCP server disconnected successfully")
	} else {
		s.LogInfo("MCP server stopped successfully")
	}

	// Generate stopped event
	s.generateEvent(events.ReasonMCPServerStopped, events.EventData{})
}

// stoppedState is the state a stop of this service settles in: Disconnected
// for a remote server -- the server keeps running remotely, muster only
// disconnected from it -- and Stopped for a local one, whose process is gone.
// Every question of whether this service is already stopped compares against
// it.
func (s *Service) stoppedState() services.ServiceState {
	if s.isRemoteServer() {
		return services.StateDisconnected
	}
	return services.StateStopped
}

// Restart restarts the MCP server service.
// This method performs a graceful restart by stopping the service first (if running),
// waiting a brief grace period, and then starting it again.
func (s *Service) Restart(ctx context.Context) error {
	s.LogInfo("Restarting MCP server service")

	// Generate recovery started event for restart operations
	s.generateEvent(events.ReasonMCPServerRecoveryStarted, events.EventData{})

	// The stop, the grace period and the start are one start attempt: a
	// Stop that arrives during any of them ends the restart, instead of the
	// start reconnecting the server after it was stopped.
	err := s.runStart(ctx, func(ctx, connectCtx context.Context) error {
		if s.IsRunning() {
			s.stop()
		}
		grace := time.NewTimer(RestartGracePeriod)
		defer grace.Stop()
		select {
		case <-grace.C:
		case <-connectCtx.Done():
			if stopErr := s.stopRequested(connectCtx); stopErr != nil {
				return stopErr
			}
			return connectCtx.Err()
		}
		return s.start(ctx, connectCtx)
	})
	if errors.Is(err, services.ErrStopRequested) {
		return err
	}
	if err != nil {
		// A 401 that Start settled in Auth Required is the outcome of this
		// recovery, not its failure: the server is reachable and answered as
		// configured, and a server whose callers bring their own credentials
		// (forwardToken, tokenExchange, or an OAuth login through muster) has
		// nothing to connect until a signed-in caller arrives. Recovery runs
		// into this on every start-up race -- the server was not answering yet,
		// its first answer is the expected 401 -- and a Warning here made each
		// installation's first minutes look broken (issue #1265). A 401 from a
		// machine identity never reaches this branch: Start classifies it as a
		// connect failure before returning.
		if api.IsAuthRequiredError(err) {
			s.generateEvent(events.ReasonMCPServerRecoveryAwaitingAuth, events.EventData{})
			return err
		}
		// Generate recovery failed event
		s.generateEvent(events.ReasonMCPServerRecoveryFailed, events.EventData{
			Error: err.Error(),
		})
		return err
	}

	// Generate recovery succeeded event
	s.generateEvent(events.ReasonMCPServerRecoverySucceeded, events.EventData{})
	return nil
}

// IsRunning checks if the MCP server is running (or connected for remote servers)
func (s *Service) IsRunning() bool {
	state := s.GetState()
	return state == services.StateRunning || state == services.StateConnected
}

// IsHealthy checks if the MCP server is healthy
func (s *Service) IsHealthy() bool {
	return s.GetHealth() == services.HealthHealthy && s.IsRunning()
}

// GetServiceType returns the service type
func (s *Service) GetServiceType() string {
	return "mcpserver"
}

// GetConfiguration returns the MCP server configuration
func (s *Service) GetConfiguration() interface{} {
	return s.definition
}

// ValidateConfiguration validates the MCP server configuration
func (s *Service) ValidateConfiguration() error {
	if s.definition == nil {
		return fmt.Errorf("MCP server definition is nil")
	}

	if s.definition.Name == "" {
		return fmt.Errorf("MCP server name is required")
	}
	if err := api.ValidateIDJAG(s.definition.Auth); err != nil {
		return err
	}

	if err := api.ValidateSigV4(string(s.definition.Type), s.definition.Auth); err != nil {
		return err
	}

	// Type-specific validation
	switch s.definition.Type {
	case api.MCPServerTypeStdio:
		if err := api.ValidateStdioAllowed(string(s.definition.Type), s.kubernetesMode); err != nil {
			return err
		}
		if s.definition.Command == "" {
			return fmt.Errorf("command is required for stdio type")
		}
	case api.MCPServerTypeStreamableHTTP, api.MCPServerTypeSSE:
		if s.definition.URL == "" {
			return fmt.Errorf("url is required for streamable-http and sse types")
		}
		// Note: timeout defaults to DefaultRemoteTimeout if not specified
	default:
		return fmt.Errorf("unsupported MCP server type: %s (supported: %s, %s, %s)",
			s.definition.Type, api.MCPServerTypeStdio, api.MCPServerTypeStreamableHTTP, api.MCPServerTypeSSE)
	}

	return nil
}

// UpdateConfiguration updates the MCP server configuration.
//
// Concurrency: must be called from the reconciler goroutine only;
// concurrent access to s.definition is not synchronized.
func (s *Service) UpdateConfiguration(newConfig interface{}) error {
	newDef, ok := newConfig.(*api.MCPServer)
	if !ok {
		return fmt.Errorf("invalid configuration type for MCP server")
	}

	if authConfigChanged(s.definition.Auth, newDef.Auth) {
		if aggregator := api.GetAggregator(); aggregator != nil {
			if err := aggregator.InvalidateServerAuth(s.GetName(), newDef.Auth); err != nil {
				return fmt.Errorf("invalidate MCP server auth: %w", err)
			}
		}
	}
	// A server that no longer takes a person's sign-in keeps no entry that
	// asks for one: the aggregator does not register it for every caller
	// while that entry exists.
	if s.definition.CanAuthenticateInteractively() && !newDef.CanAuthenticateInteractively() {
		if aggregator := api.GetAggregator(); aggregator != nil {
			if err := aggregator.DeregisterServer(s.GetName()); err != nil {
				s.LogDebug("Nothing to deregister for the changed credential: %v", err)
			}
		}
	}
	s.definition = newDef
	s.warnIfTimeoutClamped()
	return nil
}

// ConfigurationChanged returns true if the new configuration differs from the
// current one in a way that requires a restart. Description changes are excluded
// because they are metadata-only and do not affect runtime behavior.
//
// Concurrency: must be called from the reconciler goroutine only;
// concurrent access to s.definition is not synchronized.
func (s *Service) ConfigurationChanged(newConfig interface{}) bool {
	newDef, ok := newConfig.(*api.MCPServer)
	if !ok {
		return true
	}

	cur := s.definition

	if cur.URL != newDef.URL {
		s.LogDebug("Config change detected: url changed from %q to %q", cur.URL, newDef.URL)
		return true
	}
	if cur.Command != newDef.Command {
		s.LogDebug("Config change detected: command changed from %q to %q", cur.Command, newDef.Command)
		return true
	}
	if cur.Type != newDef.Type {
		s.LogDebug("Config change detected: type changed from %q to %q", cur.Type, newDef.Type)
		return true
	}
	// Only false->true matters: enabling auto-start on a stopped service requires
	// a restart. Disabling it on an already-running service is a no-op.
	if !cur.AutoStart && newDef.AutoStart {
		s.LogDebug("Config change detected: autoStart changed from false to true")
		return true
	}
	if !slices.Equal(cur.Args, newDef.Args) {
		s.LogDebug("Config change detected: args changed from %v to %v", cur.Args, newDef.Args)
		return true
	}
	if !maps.Equal(cur.Env, newDef.Env) {
		s.LogDebug("Config change detected: env changed")
		return true
	}
	if !maps.Equal(cur.Headers, newDef.Headers) {
		s.LogDebug("Config change detected: headers changed")
		return true
	}
	if !slices.Equal(cur.HeadersFrom, newDef.HeadersFrom) {
		s.LogDebug("Config change detected: headersFrom changed")
		return true
	}
	if !maps.Equal(cur.RequestMeta, newDef.RequestMeta) {
		s.LogDebug("Config change detected: meta changed")
		return true
	}
	if cur.Timeout != newDef.Timeout {
		s.LogDebug("Config change detected: timeout changed from %d to %d", cur.Timeout, newDef.Timeout)
		return true
	}
	if cur.ProgressMaxDuration() != newDef.ProgressMaxDuration() {
		s.LogDebug("Config change detected: progress.maxDuration changed from %s to %s", cur.ProgressMaxDuration(), newDef.ProgressMaxDuration())
		return true
	}
	if cur.ToolPrefix != newDef.ToolPrefix {
		s.LogDebug("Config change detected: toolPrefix changed from %q to %q", cur.ToolPrefix, newDef.ToolPrefix)
		return true
	}
	if !reflect.DeepEqual(cur.Family, newDef.Family) {
		s.LogDebug("Config change detected: family changed from %+v to %+v", cur.Family, newDef.Family)
		return true
	}
	if authConfigChanged(cur.Auth, newDef.Auth) {
		s.LogDebug("Config change detected: auth configuration changed")
		return true
	}

	return false
}

// authConfigChanged reports whether two auth configurations differ in a way that
// requires a restart. It compares the full auth spec but ignores the token-exchange
// client credentials (ClientID/ClientSecret), which are resolved from a Secret at
// runtime and stored back on the running service's definition. Those fields are
// absent from a definition freshly rebuilt from the CR (they are tagged json:"-"
// yaml:"-"), so a plain reflect.DeepEqual would always report a difference once
// credentials have loaded, causing the reconciler to restart the MCPServer on every
// pass (see giantswarm/giantswarm#37060).
func authConfigChanged(cur, next *api.MCPServerAuth) bool {
	if cur == nil || next == nil {
		return cur != next
	}
	return !reflect.DeepEqual(normalizeAuthForComparison(cur), normalizeAuthForComparison(next))
}

// normalizeAuthForComparison returns a copy of the auth config with runtime-only
// token-exchange credential fields cleared, so spec-derived fields can be compared
// without the resolved credentials skewing the result. The input is never mutated.
func normalizeAuthForComparison(auth *api.MCPServerAuth) *api.MCPServerAuth {
	if auth == nil {
		return nil
	}
	normalized := *auth
	if auth.TokenExchange != nil {
		te := auth.TokenExchange.SpecOnly()
		normalized.TokenExchange = &te
	}
	return &normalized
}

// GetServiceData implements ServiceDataProvider
func (s *Service) GetServiceData() map[string]interface{} {
	data := map[string]interface{}{
		"name":            s.definition.Name,
		"type":            s.definition.Type,
		"state":           s.GetState(),
		"health":          s.GetHealth(),
		"autoStart":       s.definition.AutoStart,
		"command":         s.definition.Command,
		"args":            s.definition.Args,
		"url":             s.definition.URL,
		"env":             s.definition.Env,
		"headers":         s.definition.Headers,
		"headersFrom":     s.definition.HeadersFrom,
		"requestMeta":     s.definition.RequestMeta,
		"timeout":         s.operationTimeout(),
		"maxCallDuration": s.definition.ProgressMaxDuration(),
		"description":     s.definition.Description,
	}

	// Include auth if configured (nil is handled as "no auth" in reconciler comparison)
	if s.definition.Auth != nil {
		data["auth"] = s.definition.Auth
	}

	if s.GetLastError() != nil {
		data["error"] = s.GetLastError().Error()
	}

	// Add client to service data if available and ready
	if client := s.GetMCPClient(); client != nil {
		data["client"] = client
		data["clientReady"] = true
		// The negotiated revision can be older than the one muster asks for,
		// so it is reported per backend rather than assumed. An empty value
		// means the handshake has not completed; the key stays absent so that
		// core_service_status and core_mcpserver_get agree.
		if versioned, ok := client.(interface{ NegotiatedProtocolVersion() string }); ok {
			if version := versioned.NegotiatedProtocolVersion(); version != "" {
				data[api.ServiceDataProtocolVersion] = version
			}
		}
	} else {
		data["clientReady"] = false
	}

	// Add tool prefix, family and namespace for aggregator registration. The
	// namespace is the default for the definition's Secret references; it is
	// absent in filesystem mode rather than reported as an empty string.
	data["toolPrefix"] = s.definition.ToolPrefix
	data["family"] = s.definition.Family
	if s.definition.Namespace != "" {
		data["namespace"] = s.definition.Namespace
	}
	if s.definition.UID != "" {
		data[api.ServiceDataUID] = s.definition.UID
	}
	if !s.definition.CreatedAt.IsZero() {
		data[api.ServiceDataCreatedAt] = s.definition.CreatedAt
	}

	// Add failure tracking data for unreachable server detection (thread-safe
	// read). The orchestrator's retry loop and the reconciler's status sync
	// both read these keys.
	s.failureMutex.RLock()
	data[api.ServiceDataConsecutiveFailures] = s.consecutiveFailures
	if s.lastAttempt != nil {
		data[api.ServiceDataLastAttempt] = *s.lastAttempt
	}
	if s.nextRetryAfter != nil {
		data[api.ServiceDataNextRetryAfter] = *s.nextRetryAfter
	}
	if s.lastFailureHTTPStatus != 0 {
		data[api.ServiceDataLastFailureHTTPStatus] = s.lastFailureHTTPStatus
	}
	s.failureMutex.RUnlock()

	s.healthEventMutex.Lock()
	data[api.ServiceDataHealthCheckFailures] = s.healthCheckFailures
	s.healthEventMutex.Unlock()

	s.sessionAuthServiceData(data)
	var refusedCredentialErr *sharedCredentialRefusedError
	switch lastErr := s.GetLastError(); {
	case errors.As(lastErr, &refusedCredentialErr):
		data[api.ServiceDataFailureReason] = api.FailureReasonSharedCredentialRefused
	case errors.Is(lastErr, api.ErrAuthorizationServerConflict):
		data[api.ServiceDataFailureReason] = api.FailureReasonAuthorizationServerConflict
	case errors.Is(lastErr, api.ErrPrincipalAudienceNotAllowed):
		data[api.ServiceDataFailureReason] = api.FailureReasonPrincipalAudienceNotAllowed
	case errors.Is(lastErr, api.ErrGrantAppNotAllowed):
		data[api.ServiceDataFailureReason] = api.FailureReasonGrantAppNotAllowed
	}

	return data
}

// CheckHealth implements HealthChecker. The orchestrator calls it
// periodically for every connected or running server. A failed probe is
// counted and returned; at HealthCheckFailureThreshold failures in a row the
// client is closed and the server moves to Failed with a reconnect due at
// once, so the orchestrator's retry loop -- the one place that restarts
// servers -- picks it up on its next tick. A passing probe resets the count.
//
// Not every server has something to probe, and not every error says
// something about the connection:
//   - A server reached with the caller's identity (forwardToken,
//     tokenExchange) or protected by OAuth is served per session; the
//     service holds no shared client after a login synced it to Connected,
//     and the aggregator tracks those connections per session.
//   - A server that is not Running/Connected is someone else's: a Stop or
//     Restart closed the client under the probe.
//   - A JSON-RPC error reply came from a live server that did not like the
//     request; a context error is muster shutting down, not the backend.
func (s *Service) CheckHealth(ctx context.Context) (services.HealthStatus, error) {
	if !s.IsRunning() || s.definition.Auth.UsesSessionAuth() {
		return s.GetHealth(), nil
	}
	client := s.GetMCPClient()
	if client == nil {
		return s.GetHealth(), nil
	}

	probeCtx, cancel := s.probeContext(ctx)
	defer cancel()
	if err := probe(probeCtx, client); err != nil {
		if ctx.Err() != nil || !isConnectionFailure(err) {
			s.LogDebug("Health probe error not counted: %v", err)
			return s.GetHealth(), nil
		}
		return s.recordHealthCheckFailure(err)
	}

	s.resetHealthCheckEventGate()
	s.UpdateHealth(services.HealthHealthy)
	return services.HealthHealthy, nil
}

// probeContext bounds one probe by the same budget the server's initialize
// gets: spec.timeout for a remote server (DefaultRemoteTimeout when unset),
// the stdio default for a subprocess. A slow backend configured with a long
// timeout is not failed by a probe deadline shorter than its own.
func (s *Service) probeContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if s.definition.Type == api.MCPServerTypeStdio {
		return context.WithTimeout(ctx, mcpserver.DefaultStdioInitTimeout)
	}
	return s.getRemoteInitContext(ctx)
}

// probe sends one request the backend has to answer. That is an MCP ping,
// except on a connection that negotiated protocol 2026-07-28, where ping no
// longer exists and mcp-go answers it locally without any I/O; such a
// backend is asked for tools/list instead.
func probe(ctx context.Context, client interface{}) error {
	if versioned, ok := client.(interface{ NegotiatedProtocolVersion() string }); ok && mcp.IsModernProtocol(versioned.NegotiatedProtocolVersion()) {
		lister, ok := client.(interface {
			ListTools(context.Context) ([]mcp.Tool, error)
		})
		if !ok {
			return nil
		}
		if _, err := lister.ListTools(ctx); err != nil {
			return fmt.Errorf("MCP tools/list failed: %w", err)
		}
		return nil
	}
	pinger, ok := client.(interface{ Ping(context.Context) error })
	if !ok {
		return nil
	}
	if err := pinger.Ping(ctx); err != nil {
		return fmt.Errorf("MCP ping failed: %w", err)
	}
	return nil
}

// isConnectionFailure reports whether a probe error means the backend did not
// answer. A JSON-RPC error reply (method not found from a proxy that does not
// implement ping, invalid params, ...) is an answer, and a cancelled context
// is the caller's doing; neither is a dead connection.
func isConnectionFailure(err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}
	for _, rpc := range []error{mcp.ErrParseError, mcp.ErrInvalidRequest, mcp.ErrMethodNotFound, mcp.ErrInvalidParams, mcp.ErrInternalError} {
		if errors.Is(err, rpc) {
			return false
		}
	}
	return true
}

// recordHealthCheckFailure counts a failed probe. Below the threshold the
// health is left as it is. At the threshold the client is closed, the server
// moves to Failed with a reconnect due at once -- which withdraws its tools,
// shows in the CR status and hands it to the retry loop -- and
// MCPServerHealthCheckFailed is emitted once. The reconnect schedule's own
// failure count is left alone so the backoff of the attempts that follow is
// not inflated by the probes.
func (s *Service) recordHealthCheckFailure(err error) (services.HealthStatus, error) {
	if !s.IsRunning() {
		return s.GetHealth(), err
	}

	s.healthEventMutex.Lock()
	s.healthCheckFailures++
	failures := s.healthCheckFailures
	s.healthEventMutex.Unlock()

	if failures < HealthCheckFailureThreshold {
		s.LogWarn("Health check failure %d of %d: %v", failures, HealthCheckFailureThreshold, err)
		return s.GetHealth(), err
	}

	s.LogWarn("Health check failure %d of %d, closing the client and scheduling a reconnect: %v", failures, HealthCheckFailureThreshold, err)
	if cerr := s.closeClient(); cerr != nil {
		s.LogWarn("Error closing client after failed health checks: %v", cerr)
	}
	now := clock.Now()
	s.failureMutex.Lock()
	s.nextRetryAfter = &now
	s.retryBackoff = 0
	s.reconnectAfterProbe = true
	s.failureMutex.Unlock()

	s.UpdateState(services.StateFailed, services.HealthUnhealthy, err)
	s.emitHealthCheckFailedOnce(fmt.Sprintf("%d consecutive failures: %v", failures, err))
	return services.HealthUnhealthy, err
}

// emitHealthCheckFailedOnce emits MCPServerHealthCheckFailed only on the
// transition into the unhealthy state. Subsequent failing health checks while
// already unhealthy are suppressed so the 30s poll loop does not produce an
// event every interval for a persistently-failing server (the dominant source
// of event spam that kept the feature disabled in production).
func (s *Service) emitHealthCheckFailedOnce(errMsg string) {
	s.healthEventMutex.Lock()
	already := s.healthEventUnhealthy
	s.healthEventUnhealthy = true
	s.healthEventMutex.Unlock()
	if already {
		return
	}
	s.generateEvent(events.ReasonMCPServerHealthCheckFailed, events.EventData{
		Error: errMsg,
	})
}

// resetHealthCheckEventGate clears the failure count and the unhealthy gate
// after a passing probe, a successful start or a stop, so the next run of
// failures is counted from zero and its transition emits a fresh event.
func (s *Service) resetHealthCheckEventGate() {
	s.healthEventMutex.Lock()
	s.healthCheckFailures = 0
	s.healthEventUnhealthy = false
	s.healthEventMutex.Unlock()
}

// GetHealthCheckInterval implements HealthChecker
func (s *Service) GetHealthCheckInterval() time.Duration {
	// Fixed default health check interval since MCP servers no longer define their own health check interval
	// Health checking is managed by the service orchestrator
	return 30 * time.Second
}

// GetLogContext returns the logging context for this service
func (s *Service) GetLogContext() string {
	return fmt.Sprintf("MCPServerService-%s", s.GetName())
}

// LogInfo logs an info message with service context
func (s *Service) LogInfo(format string, args ...interface{}) {
	logging.Info(s.GetLogContext(), format, args...)
}

// LogDebug logs a debug message with service context
func (s *Service) LogDebug(format string, args ...interface{}) {
	logging.Debug(s.GetLogContext(), format, args...)
}

// LogError logs an error message with service context
func (s *Service) LogError(err error, format string, args ...interface{}) {
	logging.Error(s.GetLogContext(), err, format, args...)
}

// LogWarn logs a warning message with service context
func (s *Service) LogWarn(format string, args ...interface{}) {
	logging.Warn(s.GetLogContext(), format, args...)
}

// getRemoteInitContext creates a context with the appropriate timeout for remote MCP client initialization.
// Uses the configured timeout if set, otherwise falls back to DefaultRemoteTimeout.
func (s *Service) getRemoteInitContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, s.operationTimeout())
}

// operationTimeout is spec.timeout, DefaultRemoteTimeout when unset: the
// budget every operation of the server's client runs under, a stdio tool
// call as much as a remote one. For a remote server the first connect, the
// health probe and the session-recovery handshake run under it as well.
func (s *Service) operationTimeout() time.Duration {
	timeout, _ := s.definition.OperationTimeout()
	return timeout
}

// warnIfTimeoutClamped logs once per definition that spec.timeout is above
// api.MaxTimeoutSeconds and is applied as that maximum.
func (s *Service) warnIfTimeoutClamped() {
	if timeout, clamped := s.definition.OperationTimeout(); clamped {
		s.LogWarn("spec.timeout %ds is above the maximum of %ds; using %s", s.definition.Timeout, api.MaxTimeoutSeconds, timeout)
	}
}

// createAndInitializeClient creates the appropriate MCP client based on the server type.
// This uses the factory pattern via NewMCPClientFromType to create the correct client.
//
// Note: This method assumes ValidateConfiguration() has already been called.
// It does not perform redundant validation checks.
//
// If the server returns a 401 during initialization, an AuthRequiredError is returned
// containing OAuth information that can be used to initiate the authentication flow.
func (s *Service) createAndInitializeClient(ctx context.Context) error {
	s.clientInitMutex.Lock()
	defer s.clientInitMutex.Unlock()

	// Refuse here and not only at admission: this is the call that spawns the
	// process, so it also covers definitions that reached the orchestrator
	// through a path with no aggregator tool call behind it (issue #1067).
	if err := api.ValidateStdioAllowed(string(s.definition.Type), s.kubernetesMode); err != nil {
		return err
	}

	// The values of spec.headersFrom are read now, at the connect, into the
	// client's configuration only: the definition and the service data keep
	// the references.
	// Note: Headers can be nil - the factory and client constructors handle nil maps gracefully
	headers, err := mcpserver.ResolveHeaders(ctx, s.secretOwner(), s.definition.Headers, s.definition.HeadersFrom)
	if err != nil {
		return err
	}

	// Build client configuration from service definition
	config := mcpserver.MCPClientConfig{
		Name:            s.definition.Name,
		Command:         s.definition.Command,
		Args:            s.definition.Args,
		Env:             s.definition.Env,
		URL:             s.definition.URL,
		Headers:         headers,
		RequestMeta:     s.definition.RequestMeta,
		Auth:            s.definition.Auth,
		Timeout:         s.operationTimeout(),
		MaxCallDuration: s.definition.ProgressMaxDuration(),
		Transport:       api.ServerTransport(s.definition.Name),
	}

	// Use factory to create the appropriate client type
	client, err := mcpserver.NewMCPClientFromType(s.definition.Type, config)
	if err != nil {
		return fmt.Errorf("failed to create MCP client: %w", err)
	}

	s.LogDebug("Created %s MCP client for %s", s.definition.Type, s.GetName())

	// Determine timeout based on server type
	var initCtx context.Context
	var cancel context.CancelFunc
	if s.definition.Type == api.MCPServerTypeStdio {
		initCtx, cancel = context.WithTimeout(ctx, mcpserver.DefaultStdioInitTimeout)
	} else {
		initCtx, cancel = s.getRemoteInitContext(ctx)
	}
	defer cancel()

	// The serverInfo of every handshake, a recovered session's included,
	// reaches status.icon. The client is closed with the service, after
	// which it completes no handshake.
	if observer, ok := client.(mcpserver.HandshakeObserver); ok {
		name := s.GetName()
		observer.OnHandshake(func(impl mcp.Implementation) { servericon.Record(name, impl) })
	}

	// Initialize the client
	if err := client.Initialize(initCtx); err != nil {
		// Check if this is an authentication required error. errors.As walks
		// the wrap chain so that wrappers from future mcp-go versions do not
		// re-break this detection path.
		var authErr *mcpserver.AuthRequiredError
		if errors.As(err, &authErr) {
			s.LogInfo("Server %s requires authentication (401)", s.GetName())
			// Return the auth error directly so the caller can handle it
			return authErr
		}
		return fmt.Errorf("failed to initialize %s MCP client: %w", s.definition.Type, err)
	}

	s.connected.Store(&connectedClient{client: client})
	s.LogDebug("%s MCP client initialized successfully for %s", s.definition.Type, s.GetName())
	return nil
}

// closeClient closes the MCP client, which also terminates the process
func (s *Service) closeClient() error {
	s.clientInitMutex.Lock()
	defer s.clientInitMutex.Unlock()

	held := s.connected.Swap(nil)
	if held == nil {
		return nil
	}

	// Close the client - this handles both MCP protocol cleanup and process termination
	if closer, ok := held.client.(interface{ Close() error }); ok {
		if err := closer.Close(); err != nil {
			s.LogWarn("Error closing MCP client: %v", err)
			return err
		} else {
			s.LogDebug("MCP client closed successfully")
		}
	}
	return nil
}

// GetMCPClient returns the service's initialized MCP client, nil while none
// is. It does not wait for a connect in flight.
func (s *Service) GetMCPClient() interface{} {
	if held := s.connected.Load(); held != nil {
		return held.client
	}
	return nil
}

// IsClientReady reports whether the service holds an initialized MCP client.
// It does not wait for a connect in flight.
func (s *Service) IsClientReady() bool {
	return s.connected.Load() != nil
}

// connectedClient boxes an MCP client for Service.connected.
type connectedClient struct {
	client interface{}
}

// generateEvent creates a Kubernetes event for this MCPServer service
func (s *Service) generateEvent(reason events.EventReason, data events.EventData) {
	eventManager := api.GetEventManager()
	if eventManager == nil {
		logging.Debug(s.GetLogContext(), "Event manager not available, skipping event generation")
		return
	}

	// Associate MCPServer lifecycle events with the MCPServer CRD resource in
	// the configured muster namespace so they are not orphaned in "default".
	// A server outside muster's namespace is named "<namespace>/<name>"
	// (api.MCPServerKey); its events are filed on its own object.
	namespace := eventManager.DefaultNamespace()
	if namespace == "" {
		namespace = "default"
	}
	namespace, name := api.MCPServerObject(s.GetName(), namespace)
	objectRef := api.ObjectReference{
		Kind:      "MCPServer",
		Name:      name,
		Namespace: namespace,
	}

	err := eventManager.CreateEventWithData(context.Background(), objectRef, string(reason), data.ToAPI())
	if err != nil {
		logging.Debug(s.GetLogContext(), "Failed to generate event %s: %v", string(reason), err)
	} else {
		logging.Debug(s.GetLogContext(), "Generated event %s for MCPServer service %s", string(reason), s.GetName())
	}
}

// isRemoteServer returns true if this is a remote MCP server (streamable-http or sse)
// as opposed to a local stdio server. Remote servers are subject to network
// connectivity issues and unreachable state tracking.
func (s *Service) isRemoteServer() bool {
	return s.definition.Type.IsRemote()
}

// isTransientConnectivityError checks if an error is a transient network/connectivity
// error that should count towards the unreachable threshold.
//
// Transient errors are temporary issues that may resolve with retry:
// - Connection refused (server not listening)
// - Network unreachable (routing issues)
// - DNS resolution failures
// - Timeouts
// - HTTP 5xx server errors (500-511)
// - A 4xx other than 401 to the initialize POST (the path is not served yet)
//
// Configuration errors (certificates, TLS) are NOT transient and should fail
// immediately without counting towards unreachable threshold, as they won't
// resolve without user intervention. This holds for an untyped error only: a
// typed error below keeps its own answer, so a TokenEndpointUnavailableError
// that wraps a certificate error is retried on the backoff.
func (s *Service) isTransientConnectivityError(err error) bool {
	if err == nil {
		return false
	}

	// The typed errors below are checked before the configuration error
	// patterns: their text carries names chosen by the user (a Secret, a key,
	// a header), and a name such as "tls-certificate-token" must not read as
	// a TLS misconfiguration and stop the retry.

	// A principalAudience or grantApp the platform does not list for the
	// server's URL changes only with muster's configuration or the server's
	// spec, both of which restart the server: no retry. Its URL, in the text,
	// must not read as a connection error ("eof").
	if errors.Is(err, api.ErrPrincipalAudienceNotAllowed) || errors.Is(err, api.ErrGrantAppNotAllowed) {
		return false
	}

	// A credential that could not be resolved is retryable: the causes are all
	// external and fixable while muster keeps running (a projected token not
	// there yet, a role not deployed, an STS outage), so the server must not
	// settle into a failure that only a pod restart clears.
	if errors.Is(err, mcpserver.ErrAWSCredentialsUnavailable) {
		return true
	}

	// A 401 only reaches here for an auth type with no interactive login: the
	// interactive path returns before the failure handling. For a machine
	// identity that means the signing configuration or the credential is wrong,
	// both of which change without a restart, so keep retrying with backoff.
	// The same goes for a shared credential, whose Secret is read again at
	// every attempt.
	var machineErr *machineIdentityUnauthorizedError
	var sharedErr *sharedCredentialRefusedError
	var authErr *mcpserver.AuthRequiredError
	if errors.As(err, &machineErr) || errors.As(err, &sharedErr) || errors.As(err, &authErr) {
		return true
	}

	// The client credentials Secret of a token exchange is missing or
	// unreadable: GitOps delivers it later, so the server is retried with
	// backoff and reads Awaiting Session on its own once the Secret exists.
	var credentialsErr *api.TokenExchangeCredentialsError
	if errors.As(err, &credentialsErr) {
		return true
	}

	// The Secret of a spec.headersFrom entry is missing or unreadable: Flux
	// applies the MCPServer and its Secret in any order, and an ExternalSecret
	// lands later, so the server is retried with backoff and connects on its
	// own once the Secret exists.
	var headerSecretErr *mcpserver.HeaderSecretError
	if errors.As(err, &headerSecretErr) {
		return true
	}

	// The client Secret of spec.auth.authorizationServer is refused: binding
	// it needs no restart, so the server is retried with backoff.
	var pinErr *pinSecretError
	if errors.As(err, &pinErr) {
		return true
	}

	// An older MCPServer describes the same authorization server differently:
	// the conflict ends when either spec changes or the other MCPServer goes,
	// none of which restarts this server, so it is retried with backoff.
	if errors.Is(err, api.ErrAuthorizationServerConflict) {
		return true
	}

	// The token endpoint of a token exchange did not answer its probe: the
	// MCP endpoint is up, the authorization server is not reachable yet, so
	// the probe is repeated with backoff and the server reads Awaiting
	// Session on its own once the token endpoint answers (issue #1368).
	var unavailableErr *api.TokenEndpointUnavailableError
	if errors.As(err, &unavailableErr) {
		return true
	}

	// A 4xx other than 401 to the initialize POST: the endpoint is up but does
	// not serve the MCP protocol on that path right now -- a backend whose
	// route is being rolled out answers 404 until the new pod takes it over, a
	// server that speaks only legacy SSE answers 405. Both are corrected
	// outside muster, so the server is retried with backoff and recovers on
	// its own once the path answers, instead of reading Failed until someone
	// restarts it (issue #1295). The streamable-http client types it with the
	// status; the transport's bare sentinel from any other client counts too.
	var refusedErr *mcpserver.InitializeRefusedError
	if errors.As(err, &refusedErr) || errors.Is(err, transport.ErrLegacySSEServer) {
		return true
	}

	// Configuration errors should fail fast, not count towards unreachable
	if s.isConfigurationError(err) {
		return false
	}

	errStr := strings.ToLower(err.Error())

	// Check for net.OpError (connection refused, timeout, no route to host)
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}

	// Check for DNS errors
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}

	// Transient connectivity patterns - these may resolve with retry
	transientPatterns := []string{
		"connection refused",
		"connection reset",
		"connection timed out",
		"no such host",
		"network is unreachable",
		"host is unreachable",
		"no route to host",
		"dial tcp",
		"dial unix",
		"i/o timeout",
		"eof",
		"connection closed",
	}

	for _, pattern := range transientPatterns {
		if strings.Contains(errStr, pattern) {
			return true
		}
	}

	// HTTP 5xx errors are transient server errors that may resolve with retry.
	// Check numeric status codes 500-511 (covers all standard 5xx codes)
	for code := 500; code <= 511; code++ {
		if strings.Contains(errStr, fmt.Sprintf("status %d", code)) {
			return true
		}
	}

	// Also check common descriptive error messages for 5xx responses
	http5xxDescriptive := []string{
		"internal server error",
		"bad gateway",
		"service unavailable",
		"gateway timeout",
		"http version not supported",
		"variant also negotiates",
	}

	for _, pattern := range http5xxDescriptive {
		if strings.Contains(errStr, pattern) {
			return true
		}
	}

	// Context timeout/deadline exceeded also count as transient connectivity issues
	if strings.Contains(errStr, "context deadline exceeded") ||
		strings.Contains(errStr, "context canceled") {
		return true
	}

	return false
}

// isConfigurationError checks if an error is a configuration issue that
// requires user intervention and should NOT be retried with exponential backoff.
// These errors won't resolve on their own - the user needs to fix the config.
func (s *Service) isConfigurationError(err error) bool {
	if err == nil {
		return false
	}

	errStr := strings.ToLower(err.Error())

	// Certificate and TLS configuration errors require user intervention
	configPatterns := []string{
		"certificate",
		"x509",
		"tls handshake",
		"certificate signed by unknown authority",
		"certificate has expired",
		"certificate is not valid",
	}

	for _, pattern := range configPatterns {
		if strings.Contains(errStr, pattern) {
			return true
		}
	}

	return false
}

// calculateNextRetryTimeLocked sets when the next retry is due. A retryAfter
// the endpoint asked for (the Retry-After of a 429 or 503, see
// retryAfterFromError) is honored as-is -- the server named the delay, so
// muster waits exactly that long instead of doubling into a wait the server
// did not ask for. Otherwise the wait is exponential backoff:
// InitialBackoff * 2^(failures-1), capped at MaxBackoff.
// MUST be called with failureMutex held.
func (s *Service) calculateNextRetryTimeLocked(retryAfter time.Duration) {
	backoffDuration := retryAfter
	if backoffDuration <= 0 {
		// Calculate backoff duration: initial * 2^(failures-1)
		backoffDuration = InitialBackoff
		for i := 1; i < s.consecutiveFailures && backoffDuration < MaxBackoff; i++ {
			backoffDuration = time.Duration(float64(backoffDuration) * BackoffMultiplier)
		}
		// The cap always wins, also over an InitialBackoff configured above it.
		backoffDuration = min(backoffDuration, MaxBackoff)
	}

	nextRetry := clock.Now().Add(backoffDuration)
	s.nextRetryAfter = &nextRetry
	s.retryBackoff = backoffDuration
}

// httpOutcomeLocked names the failed attempt's HTTP outcome: "endpoint
// answered HTTP 504" or "no HTTP response". MUST be called with failureMutex
// held.
func (s *Service) httpOutcomeLocked() string {
	if s.lastFailureHTTPStatus != 0 {
		return "endpoint answered HTTP " + strconv.Itoa(s.lastFailureHTTPStatus)
	}
	return "no HTTP response"
}

// retryScheduleLocked describes the failed attempt's outcome and the
// scheduled retry for logs and the MCPServerFailed event, e.g.
// "endpoint answered HTTP 504, next retry in 2m0s at 2026-09-05T15:57:34Z" or
// "no HTTP response, next retry in 30s at ...". MUST be called with
// failureMutex held.
func (s *Service) retryScheduleLocked(outcome string) string {
	if s.nextRetryAfter == nil {
		return outcome
	}
	return fmt.Sprintf("%s, next retry in %s at %s", outcome,
		s.retryBackoff.Round(time.Millisecond), s.nextRetryAfter.UTC().Format(time.RFC3339))
}

// httpStatusFromError returns the HTTP status code the failure carried -- typed
// on a refused initialize, named in err's text otherwise -- or 0 when there
// was none (connection refused, DNS, timeout).
func httpStatusFromError(err error) int {
	if err == nil {
		return 0
	}
	var refusedErr *mcpserver.InitializeRefusedError
	if errors.As(err, &refusedErr) {
		return refusedErr.StatusCode
	}
	match := httpStatusPattern.FindStringSubmatch(err.Error())
	if match == nil {
		return 0
	}
	status, convErr := strconv.Atoi(match[1])
	if convErr != nil {
		return 0
	}
	return status
}

// retryAfterFromError returns the delay the endpoint asked to be retried after
// -- the Retry-After a 429 or 503 to the initialize carried, on the typed
// InitializeRefusedError -- or 0 when the failure named none. The service uses
// it as the reconnect wait so a rate-limited backend is looked at again when
// it said it would be ready, not on muster's own backoff (issue #1303).
func retryAfterFromError(err error) time.Duration {
	if err == nil {
		return 0
	}
	var refusedErr *mcpserver.InitializeRefusedError
	if errors.As(err, &refusedErr) {
		return refusedErr.RetryAfter
	}
	return 0
}

// GetLastFailureHTTPStatus returns the HTTP status the endpoint answered the
// most recent failed connection attempt with, or 0 when there was no HTTP
// response or the last attempt succeeded. Thread-safe.
func (s *Service) GetLastFailureHTTPStatus() int {
	s.failureMutex.RLock()
	defer s.failureMutex.RUnlock()
	return s.lastFailureHTTPStatus
}

// GetConsecutiveFailures returns the number of consecutive connection failures.
// Thread-safe.
func (s *Service) GetConsecutiveFailures() int {
	s.failureMutex.RLock()
	defer s.failureMutex.RUnlock()
	return s.consecutiveFailures
}

// GetLastAttempt returns the time of the last connection attempt.
// This value is preserved after successful connections for diagnostic purposes.
// Thread-safe.
func (s *Service) GetLastAttempt() *time.Time {
	s.failureMutex.RLock()
	defer s.failureMutex.RUnlock()
	if s.lastAttempt == nil {
		return nil
	}
	t := *s.lastAttempt
	return &t
}

// GetNextRetryAfter returns the time after which the next retry should be attempted.
// Returns nil if no retry is scheduled (either never failed or after successful connection).
// Thread-safe.
func (s *Service) GetNextRetryAfter() *time.Time {
	s.failureMutex.RLock()
	defer s.failureMutex.RUnlock()
	if s.nextRetryAfter == nil {
		return nil
	}
	t := *s.nextRetryAfter
	return &t
}

// IsUnreachable returns true if the server is in the unreachable state.
func (s *Service) IsUnreachable() bool {
	return s.GetState() == services.StateUnreachable
}
