package aggregator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/giantswarm/muster/v5/internal/admin"
	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/approval"
	"github.com/giantswarm/muster/v5/internal/config"
	"github.com/giantswarm/muster/v5/internal/credprovider"
	"github.com/giantswarm/muster/v5/internal/egress"
	"github.com/giantswarm/muster/v5/internal/listenfds"
	internalmcp "github.com/giantswarm/muster/v5/internal/mcpserver"
	oauthstore "github.com/giantswarm/muster/v5/internal/oauth/store"
	"github.com/giantswarm/muster/v5/internal/server"
	"github.com/giantswarm/muster/v5/pkg/logging"
	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
	"github.com/giantswarm/muster/v5/pkg/observability"

	oauth "github.com/giantswarm/mcp-oauth"
	oauthhandler "github.com/giantswarm/mcp-oauth/handler"
	"github.com/giantswarm/mcp-oauth/providers"
	"github.com/giantswarm/mcp-oauth/security"
	oauthserver "github.com/giantswarm/mcp-oauth/server"
	"github.com/giantswarm/mcp-toolkit/urlelicitation"
	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/valkey-io/valkey-go"
	"golang.org/x/oauth2"
	"golang.org/x/sync/singleflight"
)

// oauthServer is the subset of OAuthHTTPServer/LazyOAuthHTTPServer used by the aggregator.
type oauthServer interface {
	SetOnAuthenticated(fn func(context.Context, string))
	ValidateTokenWithSubject(next http.Handler) http.Handler
	CreateMux() http.Handler
	Shutdown(ctx context.Context) error
	// RefreshSessionProvider forces an in-process, provider-only upstream token
	// refresh for the given token family: it refreshes the upstream (dex)
	// provider token and repopulates the SSO ID token WITHOUT rotating the
	// client's mcp refresh token. Used by getIDTokenForForwarding to recover
	// from idle-period expiry without requiring re-auth.
	//
	// The no-rotation contract is load-bearing (giantswarm#37164): a background
	// SSO refresh that rotated the client's refresh token on the ~1/s
	// re-exchange retry path tripped OAuth 2.1 refresh-token reuse detection,
	// which revoked the whole token family and deauthed the user. Every
	// background/no-request-context refresh must therefore go through this
	// provider-only path.
	RefreshSessionProvider(ctx context.Context, familyID string) error
}

// AggregatorServer implements a comprehensive MCP server that aggregates multiple backend MCP servers.
//
// The AggregatorServer is the core component responsible for:
//   - Collecting and exposing tools, resources, and prompts from multiple backend servers
//   - Managing multiple transport protocols (SSE, stdio, streamable-http)
//   - Integrating core muster tools alongside external MCP servers
//   - Providing intelligent name collision resolution
//   - Real-time capability updates when backend servers change
//   - User-scoped tool visibility for OAuth-protected servers
//
// Architecture:
// The server maintains a registry of backend MCP servers and dynamically updates its
// exposed capabilities as servers are registered/deregistered. It supports multiple
// transport protocols simultaneously and provides both external MCP compatibility
// and internal tool calling capabilities.
//
// Session-Scoped Tool Visibility:
// For OAuth-protected servers, each login session's tool view is determined by the
// CapabilityStore keyed by (sessionID, serverName). There is no session registry;
// connections are created on demand for each tool call.
//
// Thread Safety:
// All public methods are thread-safe and can be called concurrently. Internal state
// is protected by appropriate synchronization mechanisms.
type AggregatorServer struct {
	config    AggregatorConfig     // Configuration args for the aggregator
	registry  *ServerRegistry      // Registry of backend MCP servers
	mcpServer *mcpserver.MCPServer // Core MCP server implementation

	// reconnects remembers backends whose entry is removed while their
	// connection is re-established, so a call in that window waits or is
	// answered as retryable instead of "server not found".
	reconnects reconnectTracker

	// definedServers returns the servers the MCPServer definitions describe,
	// whatever their connection state; nil when no service registry backs the
	// aggregator. A pin release consults it, so a backend that stops answering
	// keeps the authorization server its definition describes.
	definedServers func() map[string]*ServerInfo

	// providerApps are the provider instances' OAuth Apps a person grants
	// once in muster, apart from any MCPServer (provider_apps.go).
	providerApps *providerAppSet

	// deviceSignIns are the device-code sign-ins of provider Apps, shared
	// by the replicas through the session store (provider_app_device_signins.go).
	deviceSignIns *deviceSignIns

	errorCallback func(error) // Callback for propagating async errors in the aggregator upwards

	// Transport-specific server instances for different communication protocols
	sseServer            *mcpserver.SSEServer            // Server-Sent Events transport
	streamableHTTPServer *mcpserver.StreamableHTTPServer // Streamable HTTP transport
	stdioServer          *mcpserver.StdioServer          // Standard I/O transport

	// HTTP servers with socket options (when socket reuse is enabled)
	httpServer []*http.Server

	// OAuth HTTP server for protecting MCP endpoints (when OAuth is enabled); nil when not configured.
	oauthHTTPServer oauthServer

	// Lifecycle management for coordinating startup and shutdown
	ctx        context.Context    // Context for coordinating shutdown
	cancelFunc context.CancelFunc // Function to cancel the context
	wg         sync.WaitGroup     // WaitGroup for background goroutines
	mu         sync.RWMutex       // Protects server state during lifecycle operations

	// Active capability tracking - manages which meta-tools are currently exposed
	toolManager    *activeItemManager // Tracks active meta-tools
	isShuttingDown bool               // Indicates whether the server is currently stopping

	// backgroundStopped is set once Stop waits for the background
	// goroutines; goBackground starts none after it.
	backgroundMu      sync.Mutex
	backgroundStopped bool

	// calls are the tool calls in flight, which Stop drains (call_drain.go).
	calls *inFlightCalls

	// Authentication rate limiting and metrics (security hardening per ADR-008)
	authRateLimiter *AuthRateLimiter // Per-user rate limiting for auth operations
	authMetrics     *AuthMetrics     // Authentication metrics for monitoring

	// pendingSignIns are the sign-in challenges sessions await, which the
	// auth_required answers of gated tool calls reuse (pending_signin.go).
	pendingSignIns pendingSignIns

	// signInElicitations are the sign-in URL elicitations sent as -32042,
	// awaiting notifications/elicitation/complete (url_elicitation.go).
	signInElicitations signInElicitations

	// approvalElicitations are the approval-page URL elicitations sent per
	// transport session, completed when the request is decided
	// (approval_elicitation.go).
	approvalElicitations approvalElicitations

	// completions carries elicitation-complete notices between the replicas
	// (approval_completion.go): Valkey pub/sub when the shared store is on
	// Valkey, in-process otherwise. Nil: this replica's own sessions only.
	completions approval.Completions

	// requestStates seals the requestState muster answers a tool call with
	// (request_state.go).
	requestStates urlelicitation.Sealer[*providers.UserInfo]

	// Per-backend tool dispatch metrics. May be nil when instrument
	// creation failed; record() is nil-safe.
	downstreamMetrics *downstreamMetrics

	// Per-session auth store tracks which sessions have authenticated to which servers.
	// Separated from capabilityStore so that clearing stale capabilities does not
	// accidentally revoke authentication (see capability freshness plan).
	// Always non-nil after NewAggregatorServer; nil checks in methods exist only
	// for test code that constructs partial AggregatorServer instances.
	authStore oauthstore.SessionAuthStore

	// Per-session capability store for OAuth servers (on-demand population).
	// Always non-nil after NewAggregatorServer.
	capabilityStore oauthstore.CapabilityStore

	// tenantOwners records which MCPServer objects own the stored sign-ins
	// of each organization namespace (see adoptTenantServer).
	tenantOwners oauthstore.TenantOwnerStore

	// tenantSweeps retries the sweeps of organization namespaces that
	// failed (see forgetTenantServer).
	tenantSweeps tenantSweepRetries

	// Per-session connection pool for reusing live MCP clients across tool calls.
	// Always non-nil after NewAggregatorServer.
	connPool *SessionConnectionPool

	// relays are the open relays of resource subscriptions, created with
	// the first (relayRegistry, resource_relay_revocation.go).
	relays     *resourceRelays
	relaysOnce sync.Once

	// tokenRefreshGroup deduplicates concurrent background token refresh
	// goroutines for the same (sessionID, serverName) key. This prevents
	// multiple tool calls from spawning parallel token exchanges.
	tokenRefreshGroup singleflight.Group

	// notifRefreshGroup deduplicates concurrent capability re-fetches
	// triggered by server-pushed notifications/tools/list_changed.
	notifRefreshGroup singleflight.Group

	// ssoBootstraps holds the fan-out in flight per session (see
	// ssoBootstrap): a session's first request starts it and is answered
	// while it runs; a later request of the session waits here for the
	// servers it needs. ssoBootstrapped records when a session's fan-out
	// last started and whether the session held auth state since then, so
	// the requests of a session that ended up with no connected server
	// (every connect failed) do not clear the person's failure backoff and
	// start a fan-out each -- the first request of a session does that
	// once, and once more after auth state it held has ended (see
	// claimSessionBootstrap). Both guarded by ssoBootstrapsMu.
	ssoBootstraps   map[string]*ssoBootstrap
	ssoBootstrapped map[string]ssoBootstrapMark
	ssoBootstrapsMu sync.Mutex

	// ssoConnect connects one SSO server for a session's fan-out. Nil means
	// establishSSOConnection; tests set it to prove the fan-out's scheduling
	// without a backend.
	ssoConnect func(ctx context.Context, info *ServerInfo, musterIssuer string) ssoConnectOutcome

	// ssoRetryAfter runs a retry muster schedules on its own after the delay:
	// an SSO connect (scheduleSSORetry) or a session's re-listing refused a
	// fresh token (relistSession). Nil means time.AfterFunc; tests set it to
	// run the retry without waiting.
	ssoRetryAfter func(delay time.Duration, retry func())

	// subjectGrantGroup deduplicates concurrent connects a session makes with
	// the person's subject-scoped grant (adoptSubjectGrant), keyed by
	// sessionID/serverName.
	subjectGrantGroup singleflight.Group

	// subjectGrantRuns deduplicates whole runs of adoptSubjectGrants (every
	// subject-scoped server) that requests start in the background past their
	// Server ready wait, keyed by sessionID and subject; each server's connect
	// within a run still goes through subjectGrantGroup.
	subjectGrantRuns singleflight.Group

	// connects is the one record of the servers each session is still
	// connecting to (sessionConnects).
	connects sessionConnects

	// discovered remembers the issuer muster learned for each server that
	// discovers a subject-scoped issuer, and its failed lookups
	// (subject_grant_discovered.go).
	discovered discoveredIssuers

	// SSO tracking for proactive SSO initialization (replaces SessionRegistry SSO methods)
	ssoTracker *ssoTracker

	// Maps user subjects to their MCP client session IDs for targeted notifications.
	// Populated in sessionToolFilter, cleaned up via OnUnregisterSession hook.
	subjectSessions *subjectSessionTracker

	// pinnedLoginRefreshes spaces the refreshes of a pinned login family
	// actor requests make.
	pinnedLoginRefreshes pinnedLoginRefreshes

	// bearerSessions ends each session keyed by a resource bearer when that
	// bearer expires (bearer_session.go).
	bearerSessions *bearerSessions
	// bearerExpiries is the latest bearer exp of each bound session, shared
	// by the replicas; nil without Valkey (bearer_expiry_store.go).
	bearerExpiries bearerExpiryStore

	// eventFollows tracks active `muster events --follow` streams per MCP
	// session so they can be cancelled when the session disconnects or starts a
	// new follow. Guarded by eventFollowsMu.
	eventFollows   map[string]*eventFollow
	eventFollowsMu sync.Mutex

	// valkeyClient is the shared Valkey client used by authStore and capabilityStore
	// when Valkey storage is configured. Nil when using in-memory stores.
	// Closed during Stop().
	valkeyClient valkey.Client

	// valkeyKeyPrefix is the key prefix used by all Valkey stores (default "muster:").
	valkeyKeyPrefix string

	// valkeyEncryptor provides AES-256-GCM encryption at rest for sensitive values
	// stored in Valkey (tokens, state). Nil when encryption is not configured.
	valkeyEncryptor *security.Encryptor

	// core is the aggregator's own tools -- core_* and workflow_<name> --
	// built from the providers once and kept until a definition changes.
	core *coreCatalogue
	// sessionCatalogue caches each session's catalogue before approvals
	// (session_catalogue.go); nil builds it on every listing.
	sessionCatalogue *sessionCatalogue

	// adminServer is the optional admin web UI listener. Nil when disabled.
	adminServer *admin.Server

	// credProvider answers the egress gateway's FetchSecret from Session
	// bindings; nil when disabled. credProviderServer is its gRPC listener.
	credProvider       *credprovider.Provider
	credProviderServer *credprovider.Server
	// sessionBindings serves the session bindings API; bindingsServer is
	// its own listener (nil without one).
	sessionBindings http.Handler
	bindingsServer  *http.Server
	bindingsAddr    string

	// approval is how calls that ask are asked (approval_gate.go).
	approval approvalSettings

	// workflowReports caches workflow definitions read to report a
	// workflow's strictest step in listings (approval_workflow.go).
	workflowReports reportedWorkflows

	// safeLists records the governed servers' safe-list entries that name
	// no tool they list (governance_safe_lists.go).
	safeLists safeListReport
}

// getValkeyClient returns the shared Valkey client if one was configured,
// or nil when using in-memory stores. Used by AggregatorManager to share the
// client with the OAuth token/state stores.
func (a *AggregatorServer) getValkeyClient() valkey.Client {
	return a.valkeyClient
}

// sessionRefresher returns a callback that delegates to the OAuth HTTP server's
// provider-only RefreshSessionProvider, or nil when OAuth is not configured.
// Callers pass this into getIDTokenForForwarding so idle-expired ID tokens are
// recovered in-process; see oauthServer.RefreshSessionProvider for the
// rotation/deauth background (giantswarm#37164).
func (a *AggregatorServer) sessionRefresher() func(context.Context, string) error {
	if a.oauthHTTPServer == nil {
		return nil
	}
	return a.oauthHTTPServer.RefreshSessionProvider
}

// getValkeyKeyPrefix returns the configured key prefix for Valkey stores.
func (a *AggregatorServer) getValkeyKeyPrefix() string {
	return a.valkeyKeyPrefix
}

// getValkeyEncryptor returns the AES-256-GCM encryptor for Valkey stores,
// or nil if encryption is not configured.
func (a *AggregatorServer) getValkeyEncryptor() *security.Encryptor {
	return a.valkeyEncryptor
}

// subjectSessionTracker maps user subjects to their MCP client session IDs
// (for targeted notifications) and to their OAuth session IDs / token family
// IDs (for the admin UI). The two ID spaces are intentionally kept separate
// because polluting the MCP-session map with OAuth IDs would break
// notification delivery.
//
// A reverse map keyed by MCP session ID allows O(1) cleanup when the
// transport session is unregistered.
type subjectSessionTracker struct {
	mu                      sync.RWMutex
	sessions                map[string]map[string]bool // sub -> set of MCP session IDs
	reverse                 map[string]string          // MCP session ID -> sub
	subjectByOAuthSessionID map[string]string          // OAuth session ID -> sub
}

func newSubjectSessionTracker() *subjectSessionTracker {
	return &subjectSessionTracker{
		sessions:                make(map[string]map[string]bool),
		reverse:                 make(map[string]string),
		subjectByOAuthSessionID: make(map[string]string),
	}
}

// TrackOAuth records a mapping from subject to OAuth session ID (token family).
// Called from sessionToolFilter and BeforeCallTool so the admin UI can render a
// subject for every live OAuth session, even ones that haven't reached the
// cap store yet.
func (t *subjectSessionTracker) TrackOAuth(sub, oauthSessionID string) {
	if sub == "" || oauthSessionID == "" {
		return
	}
	// Fast-path: if already recorded, avoid the write-lock. OAuth session IDs
	// are stable for the life of a token family, so concurrent tool calls
	// only need to write once.
	t.mu.RLock()
	if t.subjectByOAuthSessionID[oauthSessionID] == sub {
		t.mu.RUnlock()
		return
	}
	t.mu.RUnlock()

	t.mu.Lock()
	defer t.mu.Unlock()
	t.subjectByOAuthSessionID[oauthSessionID] = sub
}

// UntrackOAuth removes an OAuth session ID from the tracker. Called during
// session teardown so the map doesn't grow unbounded.
func (t *subjectSessionTracker) UntrackOAuth(oauthSessionID string) {
	if oauthSessionID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.subjectByOAuthSessionID, oauthSessionID)
}

// OAuthSubject returns the subject associated with an OAuth session ID, or
// "" if none is tracked.
func (t *subjectSessionTracker) OAuthSubject(oauthSessionID string) string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.subjectByOAuthSessionID[oauthSessionID]
}

// OAuthSessionIDs returns the set of tracked OAuth session IDs. Intended for
// admin enumeration paths.
func (t *subjectSessionTracker) OAuthSessionIDs() []string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([]string, 0, len(t.subjectByOAuthSessionID))
	for id := range t.subjectByOAuthSessionID {
		out = append(out, id)
	}
	return out
}

// OAuthSessionIDsForSubject returns the tracked OAuth session IDs (token
// families) of one subject: every live login of the person this replica has
// seen a request from. The per-session server state (auth marks, cached
// capabilities, pooled clients) is keyed by these IDs.
func (t *subjectSessionTracker) OAuthSessionIDsForSubject(sub string) []string {
	if sub == "" {
		return nil
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	var out []string
	for id, s := range t.subjectByOAuthSessionID {
		if s == sub {
			out = append(out, id)
		}
	}
	return out
}

// Track records a mapping from user subject to MCP session ID.
func (t *subjectSessionTracker) Track(sub, mcpSessionID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.sessions[sub] == nil {
		t.sessions[sub] = make(map[string]bool)
	}
	t.sessions[sub][mcpSessionID] = true
	t.reverse[mcpSessionID] = sub
}

// RemoveSession removes an MCP session ID using the reverse map for O(1) lookup.
func (t *subjectSessionTracker) RemoveSession(mcpSessionID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	sub, ok := t.reverse[mcpSessionID]
	if !ok {
		return
	}
	delete(t.reverse, mcpSessionID)
	if ids, exists := t.sessions[sub]; exists {
		delete(ids, mcpSessionID)
		if len(ids) == 0 {
			delete(t.sessions, sub)
		}
	}
}

// Subjects returns the subjects that have a live MCP session.
func (t *subjectSessionTracker) Subjects() []string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	subjects := make([]string, 0, len(t.sessions))
	for sub, ids := range t.sessions {
		if len(ids) > 0 {
			subjects = append(subjects, sub)
		}
	}
	return subjects
}

// GetSessionIDs returns the MCP session IDs for the given user subject.
func (t *subjectSessionTracker) GetSessionIDs(sub string) []string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	ids := t.sessions[sub]
	result := make([]string, 0, len(ids))
	for id := range ids {
		result = append(result, id)
	}
	return result
}

// ssoFailureKind says what an SSO failure was about, which decides how long
// the attempt is held back and how auth://status reports it.
type ssoFailureKind int

const (
	// ssoFailureAuth is a failure the person's credential caused: the backend
	// refused the forwarded or exchanged token (a 401), or the upstream
	// refresh chain broke. Retrying soon cannot help; the backoff is long and
	// the status is reauth_required.
	ssoFailureAuth ssoFailureKind = iota
	// ssoFailureTransport is a failure before the backend judged the token:
	// the backend could not be reached, timed out or answered 5xx. It says
	// nothing about the credential, so the retry comes soon and the status is
	// unreachable.
	ssoFailureTransport
	// ssoFailureFreshToken is a 401 for a forwarded token issued within
	// ssoFreshTokenWindow: the issuer may have rotated its signing key and the
	// backend (or the gateway in front of it) not have fetched the new one
	// yet. The token is likely valid, so the attempt is held back on the short
	// transport schedule, muster retries it on its own (scheduleSSORetry) and
	// the status is sso_pending.
	ssoFailureFreshToken
)

func (k ssoFailureKind) String() string {
	switch k {
	case ssoFailureTransport:
		return "transport"
	case ssoFailureFreshToken:
		return "fresh-token"
	default:
		return "auth"
	}
}

// ssoFailedEntry records when an SSO attempt failed, enabling TTL-based expiry
// with exponential backoff for repeated failures on the same server.
type ssoFailedEntry struct {
	failedAt     time.Time
	failureCount int
	kind         ssoFailureKind
	// reason is what the failed attempt reported (the connect error, with the
	// forwarded-token diagnostic for a refused token, or the upstream refresh
	// failure), kept so auth://status can say why the server is not connected
	// instead of only that it is not. Empty when the caller had nothing to
	// report.
	reason string
}

// backoff is how long the entry holds further SSO attempts back.
func (e *ssoFailedEntry) backoff() time.Duration {
	if e.kind == ssoFailureAuth {
		return ssoBackoffDuration(e.failureCount)
	}
	return ssoTransportBackoffDuration(e.failureCount)
}

// active reports whether the entry's backoff window is still open.
func (e *ssoFailedEntry) active() bool {
	return time.Since(e.failedAt) < e.backoff()
}

// ssoTrackerFailureTTL is the base duration after which a first SSO failure
// entry expires. Subsequent failures for the same user/server pair use
// exponential backoff (2x per failure) up to ssoBackoffMaxTTL.
const ssoTrackerFailureTTL = 5 * time.Minute

// ssoBackoffMaxTTL caps the exponential backoff for repeated SSO failures.
// After this many consecutive failures the retry interval stays constant.
const ssoBackoffMaxTTL = 30 * time.Minute

// ssoTrackerPendingTimeout is how long sso_pending is reported before falling
// back to auth_required. This prevents the client from being stuck in a pending
// state when an SSO attempt silently fails without being recorded.
const ssoTrackerPendingTimeout = 30 * time.Second

// ssoTransportBackoffBase is the hold-back after a first transport failure:
// long enough that a burst of new sessions does not hammer a backend that is
// down, short enough that a recovered backend is used by the next session.
const ssoTransportBackoffBase = 15 * time.Second

// ssoTransportBackoffMax caps the backoff for repeated transport failures.
const ssoTransportBackoffMax = 2 * time.Minute

// ssoFreshTokenWindow is how recently a forwarded token must have been issued
// for its 401 to count as a fresh-token refusal rather than an auth failure.
// It covers a gateway's JWKS refresh interval (agentgateway refetches a remote
// JWKS every 5 min at the soonest, never on an unknown key ID) plus a margin:
// an issuer that rotated its signing key is not trusted by the backend until
// that refresh.
const ssoFreshTokenWindow = 6 * time.Minute

// ssoBackoffDuration returns the backoff duration for the given count of auth
// failures. The first failure uses ssoTrackerFailureTTL; each subsequent
// failure doubles the wait, capped at ssoBackoffMaxTTL.
func ssoBackoffDuration(failureCount int) time.Duration {
	return doublingBackoff(ssoTrackerFailureTTL, ssoBackoffMaxTTL, failureCount)
}

// ssoTransportBackoffDuration returns the backoff duration for the given count
// of transport failures: ssoTransportBackoffBase doubling up to
// ssoTransportBackoffMax.
func ssoTransportBackoffDuration(failureCount int) time.Duration {
	return doublingBackoff(ssoTransportBackoffBase, ssoTransportBackoffMax, failureCount)
}

// doublingBackoff returns base for the first failure and doubles it for each
// further one, capped at ceiling.
func doublingBackoff(base, ceiling time.Duration, failureCount int) time.Duration {
	if failureCount <= 1 {
		return base
	}
	shift := failureCount - 1
	if shift > 6 {
		return ceiling
	}
	d := base * (1 << shift)
	if d > ceiling {
		return ceiling
	}
	return d
}

// ssoTracker tracks SSO pending and failure state per user subject and server.
// Used by on-demand SSO to record and check SSO connection status.
type ssoTracker struct {
	mu             sync.RWMutex
	pendingServers map[string]map[string]time.Time       // sub -> serverName -> firstSeen
	failedServers  map[string]map[string]*ssoFailedEntry // sub -> serverName -> entry
}

func newSSOTracker() *ssoTracker {
	return &ssoTracker{
		pendingServers: make(map[string]map[string]time.Time),
		failedServers:  make(map[string]map[string]*ssoFailedEntry),
	}
}

// IsSSOPendingWithinTimeout returns true if SSO is pending AND the pending
// duration has not exceeded ssoTrackerPendingTimeout.
func (s *ssoTracker) IsSSOPendingWithinTimeout(sub, serverName string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if m, ok := s.pendingServers[sub]; ok {
		if firstSeen, exists := m[serverName]; exists {
			return time.Since(firstSeen) < ssoTrackerPendingTimeout
		}
	}
	return false
}

// MarkSSOPendingIfNotPending atomically marks SSO as pending for a user/server
// pair if no unexpired pending record already exists. Returns true when the
// record was newly created — the caller should spawn the exchange. Returns false
// when an exchange is already in-flight — the caller should skip.
func (s *ssoTracker) MarkSSOPendingIfNotPending(sub, serverName string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m, ok := s.pendingServers[sub]; ok {
		if firstSeen, exists := m[serverName]; exists {
			if time.Since(firstSeen) < ssoTrackerPendingTimeout {
				return false
			}
			// Previous pending record expired — reset so a fresh exchange can run.
			m[serverName] = time.Now()
			return true
		}
	}
	if s.pendingServers[sub] == nil {
		s.pendingServers[sub] = make(map[string]time.Time)
	}
	s.pendingServers[sub][serverName] = time.Now()
	return true
}

// ClearSSOPending removes the pending record for a user/server pair.
// Called when SSO completes (success or failure).
func (s *ssoTracker) ClearSSOPending(sub, serverName string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m, ok := s.pendingServers[sub]; ok {
		delete(m, serverName)
		if len(m) == 0 {
			delete(s.pendingServers, sub)
		}
	}
}

// MarkSSOFailed records an auth failure for a user/server pair without a
// reason. See MarkSSOFailedWithReason.
func (s *ssoTracker) MarkSSOFailed(sub, serverName string) {
	s.MarkSSOFailedWithReason(sub, serverName, "")
}

// MarkSSOFailedWithReason records an auth failure for a user/server pair and
// why: the person's credential was refused, so the attempt is held back on the
// long backoff.
func (s *ssoTracker) MarkSSOFailedWithReason(sub, serverName, reason string) {
	s.markFailed(sub, serverName, reason, ssoFailureAuth)
}

// MarkSSOTransportFailed records a transport failure for a user/server pair
// and why: the backend was not reached or failed before judging the token, so
// the attempt is held back only on the short transport backoff.
func (s *ssoTracker) MarkSSOTransportFailed(sub, serverName, reason string) {
	s.markFailed(sub, serverName, reason, ssoFailureTransport)
}

// MarkSSOFreshTokenRefused records that the backend refused a token issued
// within ssoFreshTokenWindow, and why: the attempt is held back on the short
// transport backoff while muster retries it (see ssoFailureFreshToken).
func (s *ssoTracker) MarkSSOFreshTokenRefused(sub, serverName, reason string) {
	s.markFailed(sub, serverName, reason, ssoFailureFreshToken)
}

// markFailed records a failure of the given kind. If an active failure entry
// of the same kind already exists, the failure count is incremented to
// increase the exponential backoff, and an empty reason keeps the one already
// recorded. Otherwise a new entry is created with failureCount=1: a failure
// of the other kind starts its own schedule. A fresh-token refusal continues
// the count of one recorded within ssoFreshTokenWindow even after its backoff
// expired, because muster's own retry (scheduleSSORetry) fails it just then:
// the retries double from 15 s to 2 min instead of repeating every 15 s.
func (s *ssoTracker) markFailed(sub, serverName, reason string, kind ssoFailureKind) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failedServers[sub] == nil {
		s.failedServers[sub] = make(map[string]*ssoFailedEntry)
	}
	count := 1
	if prev, ok := s.failedServers[sub][serverName]; ok && prev.kind == kind &&
		(prev.active() || kind == ssoFailureFreshToken && time.Since(prev.failedAt) < ssoFreshTokenWindow) {
		count = prev.failureCount + 1
		if reason == "" {
			reason = prev.reason
		}
	}
	s.failedServers[sub][serverName] = &ssoFailedEntry{
		failedAt:     time.Now(),
		failureCount: count,
		kind:         kind,
		reason:       reason,
	}
}

// activeFailure returns a copy of the active (non-expired) failure entry for a
// user/server pair, or false when there is none.
func (s *ssoTracker) activeFailure(sub, serverName string) (ssoFailedEntry, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if entry, ok := s.failedServers[sub][serverName]; ok && entry.active() {
		return *entry, true
	}
	return ssoFailedEntry{}, false
}

// SSOFailureReason returns the reason recorded with the active (non-expired)
// SSO failure for a user/server pair, or "" when there is none or the failure
// was recorded without one.
func (s *ssoTracker) SSOFailureReason(sub, serverName string) string {
	entry, _ := s.activeFailure(sub, serverName)
	return entry.reason
}

// HasSSOFailed returns true if SSO has recently failed for this user/server pair.
// The effective TTL increases with consecutive failures via exponential backoff:
// for auth failures 5 min, 10 min, 20 min, capped at 30 min; for transport
// failures and refused fresh tokens 15 s doubling up to 2 min.
func (s *ssoTracker) HasSSOFailed(sub, serverName string) bool {
	_, ok := s.activeFailure(sub, serverName)
	return ok
}

// HasSSOTransportFailed returns true if the active SSO failure for this
// user/server pair is a transport failure.
func (s *ssoTracker) HasSSOTransportFailed(sub, serverName string) bool {
	entry, ok := s.activeFailure(sub, serverName)
	return ok && entry.kind == ssoFailureTransport
}

// HasSSOFreshTokenRefused returns true if the active SSO failure for this
// user/server pair is a refused fresh token, which muster retries on its own.
func (s *ssoTracker) HasSSOFreshTokenRefused(sub, serverName string) bool {
	entry, ok := s.activeFailure(sub, serverName)
	return ok && entry.kind == ssoFailureFreshToken
}

// GetFailureCount returns the number of consecutive SSO failures recorded for
// a user/server pair, or 0 if no active (non-expired) failure entry exists.
func (s *ssoTracker) GetFailureCount(sub, serverName string) int {
	entry, _ := s.activeFailure(sub, serverName)
	return entry.failureCount
}

// ClearSSOFailed removes the SSO failure record for a user/server pair.
func (s *ssoTracker) ClearSSOFailed(sub, serverName string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m, ok := s.failedServers[sub]; ok {
		delete(m, serverName)
		if len(m) == 0 {
			delete(s.failedServers, sub)
		}
	}
}

// ClearServer forgets the pending and failed SSO records of every subject for
// one server. Used when the server's auth configuration changed: what failed
// or was pending under the previous configuration says nothing about the new
// one, and a kept failure would hold the session's next SSO attempt back for
// its backoff.
func (s *ssoTracker) ClearServer(serverName string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for sub, m := range s.pendingServers {
		delete(m, serverName)
		if len(m) == 0 {
			delete(s.pendingServers, sub)
		}
	}
	for sub, m := range s.failedServers {
		delete(m, serverName)
		if len(m) == 0 {
			delete(s.failedServers, sub)
		}
	}
}

// ClearAllSSOFailed removes all SSO failure records for a user.
// Called when the session is being re-initialized (e.g. after pod restart
// or session expiry) so that previously failed servers are retried.
func (s *ssoTracker) ClearAllSSOFailed(sub string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.failedServers, sub)
}

// CleanupExpired removes SSO failure entries whose backoff window has elapsed.
// Each entry's effective TTL depends on its failure count (exponential backoff).
func (s *ssoTracker) CleanupExpired() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for sub, servers := range s.failedServers {
		for serverName, entry := range servers {
			if !entry.active() {
				delete(servers, serverName)
			}
		}
		if len(servers) == 0 {
			delete(s.failedServers, sub)
		}
	}
}

// NewAggregatorServer creates a new aggregator server with the specified configuration.
//
// This constructor initializes all necessary components but does not start any servers.
// The returned server must be started with the Start method before it can handle requests.
//
// The server is configured with:
//   - A server registry using the specified muster prefix
//   - Active item managers for tracking capabilities
//   - Per-session capability cache and SSO tracker for OAuth servers
//   - Default transport settings based on configuration
//
// Args:
//   - ctx: bounds the wait for a configured Valkey that is not answering yet
//     (see createStores); the server itself is not tied to it
//   - aggConfig: Configuration args defining server behavior, transport, and security settings
//
// Returns a configured but unstarted aggregator server ready for initialization,
// or an error when the configured session store backend cannot be reached.
func NewAggregatorServer(ctx context.Context, aggConfig AggregatorConfig, errorCallback func(error)) (*AggregatorServer, error) {
	rateLimiter := NewAuthRateLimiter(DefaultAuthRateLimiterConfig())
	stores, err := createStores(ctx, aggConfig)
	if err != nil {
		return nil, fmt.Errorf("session stores: %w", err)
	}
	musterNamespace := aggConfig.MusterNamespace
	if musterNamespace == "" {
		musterNamespace = "default"
	}
	providerApps, err := newProviderAppSet(aggConfig.ProviderApps, musterNamespace)
	if err != nil {
		return nil, fmt.Errorf("provider Apps: %w", err)
	}
	setAppOwnedIssuers(providerApps)
	oauthServer, _ := aggConfig.OAuthServer.Config.(config.OAuthServerConfig)
	requestStates, err := newRequestStateSealer(oauthServer)
	if err != nil {
		return nil, fmt.Errorf("requestState: %w", err)
	}

	var deviceStore deviceSignInStore = newMemoryDeviceSignInStore()
	var bearerExpiries bearerExpiryStore
	if stores.valkeyClient != nil {
		deviceStore = newValkeyDeviceSignInStore(stores.valkeyClient, stores.keyPrefix, stores.encryptor)
		bearerExpiries = newValkeyBearerExpiryStore(stores.valkeyClient, stores.keyPrefix)
	}

	return &AggregatorServer{
		providerApps:      providerApps,
		deviceSignIns:     newDeviceSignIns(deviceStore),
		config:            aggConfig,
		registry:          NewServerRegistry(aggConfig.MusterPrefix),
		toolManager:       newActiveItemManager(),
		errorCallback:     errorCallback,
		authRateLimiter:   rateLimiter,
		authMetrics:       NewAuthMetrics(),
		downstreamMetrics: newDownstreamMetrics(),
		authStore:         stores.authStore,
		capabilityStore:   stores.capabilityStore,
		tenantOwners:      stores.tenantOwners,
		connPool:          NewSessionConnectionPool(DefaultConnectionPoolMaxAge),
		ssoTracker:        newSSOTracker(),
		subjectSessions:   newSubjectSessionTracker(),
		bearerSessions:    newBearerSessions(),
		bearerExpiries:    bearerExpiries,
		eventFollows:      make(map[string]*eventFollow),
		valkeyClient:      stores.valkeyClient,
		valkeyKeyPrefix:   stores.keyPrefix,
		valkeyEncryptor:   stores.encryptor,
		core:              newCoreCatalogue(),
		sessionCatalogue:  newSessionCatalogue(),
		approval:          newApprovalSettings(aggConfig, stores),
		completions:       newCompletions(stores),
		requestStates:     requestStates,
	}, nil
}

// Start initializes and starts the aggregator server with all configured transports.
//
// This method performs a comprehensive startup sequence:
//  1. Creates and configures the core MCP server with full capabilities
//  2. Initializes workflow adapter if config directory is provided
//  3. Starts background monitoring of registry updates
//  4. Subscribes to tool update events from other muster components
//  5. Performs initial capability discovery and registration
//  6. Starts the appropriate transport server(s) based on configuration
//
// Transport Support:
//   - SSE: Server-Sent Events with HTTP endpoints (/sse, /message)
//   - Stdio: Standard input/output for CLI integration
//   - Streamable HTTP: HTTP-based streaming protocol (default)
//
// The method is idempotent for the same context - calling it multiple times with
// the same context will return an error indicating the server is already started.
//
// Args:
//   - ctx: Context for controlling the server lifecycle and coordinating shutdown
//
// Returns an error if startup fails at any stage, or nil on successful startup.
func (a *AggregatorServer) Start(ctx context.Context) error {
	a.mu.Lock()
	if a.mcpServer != nil {
		a.mu.Unlock()
		return fmt.Errorf("aggregator server already started")
	}

	// Create cancellable context for coordinating shutdown across all components
	a.ctx, a.cancelFunc = context.WithCancel(ctx)

	// A Valkey capability store written by an earlier muster still carries
	// its documents inline; rewrite it to the content-addressed layout.
	a.migrateCapabilityStore(a.ctx)

	// Determine the server version to report
	serverVersion := a.config.Version
	if serverVersion == "" {
		serverVersion = "dev"
	}

	// Set up hooks for session lifecycle tracking and MCP protocol logging
	hooks := &mcpserver.Hooks{}
	hooks.AddOnUnregisterSession(func(ctx context.Context, session mcpserver.ClientSession) {
		logging.InfoWithAttrsCtx(ctx, "MCP-Protocol", "Session unregistered",
			logging.TransportSessionID(session.SessionID()))
		a.subjectSessions.RemoveSession(session.SessionID())
		a.stopEventFollow(session.SessionID())
	})

	hooks.AddOnRegisterSession(func(ctx context.Context, session mcpserver.ClientSession) {
		logging.InfoWithAttrsCtx(ctx, "MCP-Protocol", "Session registered",
			logging.TransportSessionID(session.SessionID()))
	})

	hooks.AddOnRequestInitialization(a.relaySubscriptionsListen)

	hooks.AddAfterInitialize(func(ctx context.Context, _ any, msg *mcp.InitializeRequest, result *mcp.InitializeResult) {
		hideLegacySubscribe(result)
		logging.InfoWithAttrsCtx(ctx, "MCP-Protocol", "Initialize completed",
			slog.String("client", msg.Params.ClientInfo.Name+"/"+msg.Params.ClientInfo.Version),
			slog.String("protocol", string(msg.Params.ProtocolVersion)),
			logging.TransportSessionID(getTransportSessionID(ctx)),
			slog.String("serverVersion", result.ServerInfo.Version))
	})

	a.addExtensionHooks(hooks)

	hooks.AddAfterListTools(func(ctx context.Context, _ any, _ *mcp.ListToolsRequest, result *mcp.ListToolsResult) {
		toolNames := make([]string, 0, len(result.Tools))
		for _, t := range result.Tools {
			toolNames = append(toolNames, t.Name)
		}
		logging.InfoWithAttrsCtx(ctx, "MCP-Protocol", "tools/list response",
			logging.TransportSessionID(getTransportSessionID(ctx)),
			slog.String("subject", logging.TruncateIdentifier(getUserSubjectFromContext(ctx))),
			slog.Int("toolCount", len(result.Tools)),
			slog.Any("tools", toolNames))
	})

	hooks.AddBeforeCallTool(func(ctx context.Context, _ any, msg *mcp.CallToolRequest) {
		subject := getUserSubjectFromContext(ctx)
		logging.InfoWithAttrsCtx(ctx, "MCP-Protocol", "tools/call request",
			logging.TransportSessionID(getTransportSessionID(ctx)),
			slog.String("subject", logging.TruncateIdentifier(subject)),
			slog.String("tool", msg.Params.Name))

		// Ensure the admin UI can resolve subject for sessions whose MCP
		// client caches tools/list and therefore never re-hits
		// sessionToolFilter. TrackOAuth short-circuits under RLock when the
		// mapping is already recorded.
		a.subjectSessions.TrackOAuth(subject, getSessionIDFromContext(ctx))
	})

	hooks.AddAfterCallTool(func(ctx context.Context, _ any, msg *mcp.CallToolRequest, result any) {
		attrs := []slog.Attr{
			logging.TransportSessionID(getTransportSessionID(ctx)),
			slog.String("tool", msg.Params.Name),
		}
		if r, ok := result.(*mcp.CallToolResult); ok {
			attrs = append(attrs, slog.Bool("isError", r.IsError), slog.Int("contentItems", len(r.Content)))
		} else {
			attrs = append(attrs, slog.String("resultType", fmt.Sprintf("%T", result)))
		}
		logging.InfoWithAttrsCtx(ctx, "MCP-Protocol", "tools/call response", withRequestDuration(ctx, attrs)...)
	})

	hooks.AddOnError(func(ctx context.Context, id any, method mcp.MCPMethod, _ any, err error) {
		attrs := []slog.Attr{
			logging.TransportSessionID(getTransportSessionID(ctx)),
			slog.String("method", string(method)),
			slog.Any("id", id),
			slog.String("error", err.Error()),
		}
		logging.WarnWithAttrsCtx(ctx, "MCP-Protocol", "Error", withRequestDuration(ctx, attrs)...)
	})

	// WithToolFilter enables session-specific tool visibility for OAuth-authenticated servers
	// (see ADR-006: Session-Scoped Tool Visibility)
	//
	// mcpServerOptions appends the OTEL chain in the exact order the SDK
	// requires for histogram exemplars to carry the active tool-handler
	// span — see the helper's doc comment.
	opts := []mcpserver.ServerOption{
		mcpserver.WithToolFilter(a.sessionToolFilter), // Return session-specific tools for OAuth servers
		mcpserver.WithHooks(hooks),                    // Clean up subject-session mappings on disconnect
	}
	opts = append(opts, mcpServerCapabilityOptions()...)
	opts = append(opts, mcpServerOptions()...)
	a.calls = newInFlightCalls()
	opts = append(opts, mcpserver.WithToolHandlerMiddleware(a.calls.middleware()))
	opts = append(opts, mcpserver.WithToolHandlerMiddleware(a.urlElicitation()))
	mcpSrv := mcpserver.NewMCPServer("muster-aggregator", serverVersion, opts...)

	a.mcpServer = mcpSrv
	a.isShuttingDown = false
	a.backgroundMu.Lock()
	a.backgroundStopped = false
	a.backgroundMu.Unlock()

	// Start background monitoring for registry changes
	a.wg.Add(1)
	go a.monitorRegistryUpdates()

	// Start periodic cleanup for SSO failure entries
	a.wg.Add(1)
	go a.runSSOTrackerCleanup()

	// Keep the approval pending gauge, the expired count and the store gauge.
	a.wg.Add(1)
	go a.runApprovalMetrics()

	// Deliver the completion notices the other replicas publish.
	a.wg.Add(1)
	go a.runCompletions()

	// Re-list every connected server's capabilities on an interval: a backend
	// redeployed with another tool set sends no list_changed to a session it
	// has never seen (capability_poller.go).
	a.wg.Add(1)
	go a.runCapabilityPoller(CapabilityPollInterval)

	// Sweep the organization namespaces whose recorded servers went while
	// muster was down, once the MCPServer objects are listed.
	if listed := a.config.MCPServersListed; listed != nil && a.tenantOwners != nil {
		a.tenantSweeps.start(func(ctx context.Context) {
			a.sweepRecordedTenantsAtStart(ctx, listed)
		})
	}

	// Subscribe to tool update events from workflow and other managers
	// This ensures the aggregator stays synchronized with core muster components
	logging.Info("Aggregator", "Subscribing to tool update events...")
	api.SubscribeToToolUpdates(a)
	logging.Info("Aggregator", "Successfully subscribed to tool update events")

	// Release the lock before calling updateCapabilities to avoid deadlock
	a.mu.Unlock()

	// Register the auth://status resource for exposing authentication state
	// This allows agents to poll for auth requirements and enable SSO detection
	// NOTE: Must be called after releasing lock since registerAuthStatusResource acquires RLock
	a.registerAuthStatusResource()

	// Register this aggregator as the MetaToolsDataProvider (Issue #343)
	// This enables the metatools package to access tools, resources, and prompts
	// through the aggregator for the server-side meta-tools migration.
	api.RegisterMetaToolsDataProvider(a)
	logging.Info("Aggregator", "Registered as MetaToolsDataProvider")

	// Workflow runs that resume on this replica act as their starters again.
	api.RegisterWorkflowRunIdentity(a)

	// Perform initial capability discovery and registration
	a.updateCapabilities()

	// Start the configured transport server
	addr := fmt.Sprintf("%s:%d", a.config.Host, a.config.Port)

	// Listeners inherited from systemd socket activation or the test harness;
	// the Prometheus exporter's is not the aggregator's to serve.
	systemdListeners, err := listenfds.TakeAllBut(listenfds.Metrics)
	if err != nil {
		return fmt.Errorf("failed to take inherited listeners: %w", err)
	}
	useSystemdActivation := len(systemdListeners) > 0
	if useSystemdActivation {
		logging.InfoWithAttrs("Aggregator", "Inherited listeners detected (socket activation)",
			slog.Int("listeners", len(systemdListeners)))

		if a.config.Transport == config.MCPTransportStdio {
			return fmt.Errorf("stdio transport cannot be used with systemd socket activation")
		}
	}

	a.mu.Lock()

	switch a.config.Transport {
	case config.MCPTransportSSE:
		baseURL := fmt.Sprintf("http://%s:%d", a.config.Host, a.config.Port)
		a.sseServer = mcpserver.NewSSEServer(
			a.mcpServer,
			mcpserver.WithBaseURL(baseURL),
			mcpserver.WithSSEEndpoint("/sse"),                // Main SSE endpoint for events
			mcpserver.WithMessageEndpoint("/message"),        // Endpoint for sending messages
			mcpserver.WithKeepAlive(true),                    // Enable keep-alive for connection stability
			mcpserver.WithKeepAliveInterval(30*time.Second),  // Keep-alive interval
			mcpserver.WithSSEContextFunc(httpRequestContext), // Per-request toolset source (X-Muster-Toolset) and start time
			mcpserver.WithSSEMaxRequestBodyBytes(maxRequestBodyBytes),
		)

		// Create a mux that routes to both MCP and OAuth handlers
		handler, err := a.createHTTPMux(a.sseServer)
		if err != nil {
			return fmt.Errorf("failed to create HTTP mux with OAuth protection: %w", err)
		}

		if useSystemdActivation {
			logging.Info("Aggregator", "Serving the SSE transport on the inherited listeners")
			for i, listener := range systemdListeners {
				server := &http.Server{
					Handler:           handler,
					ReadHeaderTimeout: httpReadHeaderTimeout,
				}
				a.httpServer = append(a.httpServer, server)
				go func(s *http.Server, l net.Listener, index int) {
					if err := s.Serve(l); err != nil && err != http.ErrServerClosed {
						logging.Error("Aggregator", err, "listener %d: SSE server error", index)
						a.errorCallback(err)
					}
				}(server, listener, i)
			}
		} else {
			logging.InfoWithAttrs("Aggregator", "Starting MCP aggregator server with SSE transport",
				slog.String("addr", addr))
			server := &http.Server{
				Addr:              addr,
				Handler:           handler,
				ReadHeaderTimeout: httpReadHeaderTimeout,
			}
			a.httpServer = append(a.httpServer, server)
			go func() {
				if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
					logging.Error("Aggregator", err, "SSE server error")
					a.errorCallback(err)
				}
			}()
		}

	case config.MCPTransportStdio:
		// Standard I/O transport for CLI integration
		logging.Info("Aggregator", "Starting MCP aggregator server with stdio transport")
		a.stdioServer = mcpserver.NewStdioServer(a.mcpServer)
		stdioServer := a.stdioServer
		if stdioServer != nil {
			// Same rationale as createStandardMux: inject a placeholder key so
			// downstream-auth flows have a session key for the capability store.
			stdioServer.SetContextFunc(func(ctx context.Context) context.Context {
				ctx = api.WithSubject(ctx, stdioDefaultUser)
				ctx = api.WithSessionID(ctx, stdioDefaultUser)
				return withRequestStart(ctx)
			})
			go func() {
				if err := stdioServer.Listen(a.ctx, os.Stdin, os.Stdout); err != nil {
					logging.Error("Aggregator", err, "Stdio server error")
					a.errorCallback(err)
				}
			}()
		}

	case config.MCPTransportStreamableHTTP:
		fallthrough
	default:
		// Streamable HTTP transport (default) - HTTP-based streaming protocol.
		// The context func runs per POST, after mcp-go bound the client
		// session, and stashes the request's toolset source so the meta-tools
		// evaluate X-Muster-Toolset per request — never per session — and
		// the request's arrival time for the response log line.
		a.streamableHTTPServer = mcpserver.NewStreamableHTTPServer(a.mcpServer,
			mcpserver.WithHTTPContextFunc(httpRequestContext),
			mcpserver.WithMaxRequestBodyBytes(maxRequestBodyBytes))

		// Create a mux that routes to both MCP and OAuth handlers. The MCP
		// events extension, which mcp-go does not know, is served in front
		// of it (events_service.go), and so are the MCP tasks of workflow
		// runs, which mcp-go would keep in its own process: those come from
		// the run store (workflow_tasks.go).
		handler, err := a.createHTTPMux(a.eventsHandler(a.workflowTasks(a.streamableHTTPServer)))
		if err != nil {
			return fmt.Errorf("failed to create HTTP mux with OAuth protection: %w", err)
		}

		if useSystemdActivation {
			logging.Info("Aggregator", "Serving the streamable HTTP transport on the inherited listeners")
			for i, listener := range systemdListeners {
				server := &http.Server{
					Handler:           handler,
					ReadHeaderTimeout: httpReadHeaderTimeout,
				}
				a.httpServer = append(a.httpServer, server)
				go func(s *http.Server, l net.Listener, index int) {
					if err := s.Serve(l); err != nil && err != http.ErrServerClosed {
						logging.Error("Aggregator", err, "listener %d: Streamable HTTP server error", index)
						a.errorCallback(err)
					}
				}(server, listener, i)
			}
		} else {
			logging.InfoWithAttrs("Aggregator", "Starting MCP aggregator server with streamable-http transport",
				slog.String("addr", addr))
			server := &http.Server{
				Addr:              addr,
				Handler:           handler,
				ReadHeaderTimeout: httpReadHeaderTimeout,
			}
			a.httpServer = append(a.httpServer, server)
			go func() {
				if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
					logging.Error("Aggregator", err, "Streamable HTTP server error")
					a.errorCallback(err)
				}
			}()
		}
	}
	a.mu.Unlock()

	// Start the optional admin web UI on a separate listener. Failure to
	// bind the admin port is logged but not fatal: the aggregator itself is
	// already serving and we do not want admin problems to take it down.
	if a.config.Admin.Enabled {
		adminCfg := admin.Config{
			BindAddress:  a.config.Admin.BindAddress,
			Port:         a.config.Admin.Port,
			Token:        a.config.Admin.Token,
			AllowedHosts: a.config.Admin.AllowedHosts,
		}
		adminSrv, err := admin.NewServer(adminCfg, a.adminDeps())
		if err != nil {
			logging.Error("Aggregator", err, "Failed to construct admin server (port %d)", adminCfg.Port)
		} else if err := adminSrv.Start(); err != nil {
			logging.Error("Aggregator", err, "Failed to start admin server on %s", adminSrv.Addr())
		} else {
			a.mu.Lock()
			a.adminServer = adminSrv
			a.mu.Unlock()
			logging.InfoWithAttrs("Aggregator", "Admin UI listening",
				slog.String("addr", adminSrv.Addr()))
		}
	}

	if err := a.startCredentialProvider(ctx); err != nil {
		return err
	}

	return nil
}

// Stop gracefully shuts down the aggregator server and all its components.
//
// This method performs a coordinated shutdown sequence:
//  1. Cancels the context to signal shutdown to all background routines
//  2. Shuts down all transport servers with a timeout
//  3. Waits for background routines to complete
//  4. Deregisters all backend servers to clean up connections
//  5. Resets internal state to allow for restart
//
// The shutdown process includes:
//   - Graceful shutdown of HTTP-based transports with a 5-second timeout
//   - Automatic shutdown of stdio transport via context cancellation
//   - Cleanup of all registered backend MCP servers
//   - Synchronization with background monitoring routines
//
// The method is idempotent - calling it multiple times is safe and will not
// cause errors or duplicate cleanup operations.
//
// Args:
//   - ctx: Context for controlling the shutdown timeout and operations
//
// Returns an error if shutdown encounters issues, though cleanup continues regardless.
func (a *AggregatorServer) Stop(ctx context.Context) error {
	a.mu.Lock()
	if a.isShuttingDown {
		a.mu.Unlock()
		return nil
	} else if a.mcpServer == nil {
		a.mu.Unlock()
		return fmt.Errorf("aggregator server not started")
	}

	a.isShuttingDown = true // Prevent further updates during shutdown
	logging.Info("Aggregator", "Stopping MCP aggregator server")

	// Capture references before releasing lock to avoid race conditions
	cancelFunc := a.cancelFunc
	httpServer := a.httpServer
	adminServer := a.adminServer
	a.adminServer = nil
	calls := a.calls
	a.mu.Unlock()

	// Drain the tool calls in flight while their backends, credentials and
	// stores are still up: the ones that finish within the grace period
	// answer, the rest answer interrupted, so their callers call again on
	// another replica instead of reading a backend's cancellation.
	if calls != nil {
		calls.drain(ctx, callDrainGrace)
	}

	// Shut down the admin listener first — it is cheap and has no in-flight
	// MCP work to wait for.
	if adminServer != nil {
		if err := adminServer.Stop(ctx); err != nil {
			logging.WarnWithAttrs("Aggregator", "Error shutting down admin server",
				slog.String("error", err.Error()))
		}
	}

	a.stopCredentialProvider(ctx)
	a.deviceSignIns.shutdown()

	// Cancel context to signal shutdown to all background routines
	if cancelFunc != nil {
		cancelFunc()
	}
	a.tenantSweeps.stop()

	// Shutdown transport servers with timeout
	shutdownCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	// Shutdown custom HTTP servers first (they take priority over MCP servers)
	if len(httpServer) > 0 {
		for _, s := range httpServer {
			if err := s.Shutdown(shutdownCtx); err != nil {
				logging.Error("Aggregator", err, "Error shutting down HTTP server")
			}
		}
	}

	if a.oauthHTTPServer != nil {
		if err := a.oauthHTTPServer.Shutdown(shutdownCtx); err != nil {
			logging.WarnWithAttrs("Aggregator", "Error shutting down OAuth HTTP server",
				slog.String("error", err.Error()))
		}
	}

	// Note: Stdio server stops automatically on context cancellation, no explicit shutdown needed

	// Wait for all background routines to complete; none starts from here on.
	a.stopBackground()
	a.wg.Wait()

	if a.bearerSessions != nil {
		a.bearerSessions.stop()
	}

	// Stop the reaper and drain the connection pool before deregistering
	// servers so that pooled clients are closed cleanly.
	if a.connPool != nil {
		a.connPool.Stop()
		a.connPool.DrainAll()
	}

	// Clean up all registered backend servers
	for name := range a.registry.GetAllServers() {
		if err := a.registry.Deregister(name); err != nil {
			logging.WarnWithAttrs("Aggregator", "Error deregistering server",
				slog.String("server", name), slog.String("error", err.Error()))
		}
	}

	// Stop auth rate limiter background cleanup goroutine
	if a.authRateLimiter != nil {
		a.authRateLimiter.Stop()
	}

	// Stop auth store (cleans up timers for in-memory impl).
	type stopper interface{ Stop() }
	if s, ok := a.authStore.(stopper); ok {
		s.Stop()
	}

	// Stop capability store (cleans up timers for in-memory impl).
	if s, ok := a.capabilityStore.(stopper); ok {
		s.Stop()
	}

	// Close shared Valkey client (if Valkey-backed stores were used).
	if a.valkeyClient != nil {
		a.valkeyClient.Close()
	}

	// Reset internal state to allow for clean restart
	a.mu.Lock()
	a.mcpServer = nil
	a.sseServer = nil
	a.streamableHTTPServer = nil
	a.stdioServer = nil
	a.httpServer = nil
	a.mu.Unlock()

	return nil
}

// RegisterServer registers a new backend MCP server with the aggregator.
//
// This method adds a backend MCP server to the aggregator's registry, making its
// tools, resources, and prompts available through the aggregated interface.
// The registration process includes client initialization and capability discovery.
//
// Args:
//   - ctx: Context for the registration operation and capability queries
//   - registration: Server identification (name, toolPrefix, family)
//   - client: MCP client interface for communicating with the backend server
//
// Returns an error if registration fails due to naming conflicts, client issues,
// or communication problems with the backend server.
func (a *AggregatorServer) RegisterServer(ctx context.Context, registration ServerRegistration, client MCPClient) error {
	logging.InfoWithAttrs("Aggregator", "RegisterServer called",
		slog.String("server", registration.Name))

	adoptCtx, cancelAdopt := context.WithTimeout(ctx, tenantForgetTimeout)
	err := a.adoptTenantServer(adoptCtx, registration, nil, "")
	cancelAdopt()
	if err != nil {
		return err
	}

	// Wire the notification handler before registration so Initialize()
	// (called inside Register) forwards it to the underlying mcp-go client.
	client.OnNotification(func(notif mcp.JSONRPCNotification) {
		if isCapabilityNotification(notif.Method) {
			a.handleNonOAuthCapabilityChanged(registration.Name)
		}
	})
	a.observeSharedRecovery(registration.Name, client)

	if err := a.registry.Register(ctx, registration, client); err != nil {
		if observer, ok := client.(sessionRecoveryObserver); ok {
			observer.OnSessionRecovered(nil)
		}
		return err
	}
	a.reconnects.settled(registration.Name)
	if info, ok := a.registry.GetServerInfo(registration.Name); ok {
		if err := a.pinAuthorizationServer(ctx, info); err != nil {
			// Logins for this server retry the pin (auth_tools), so a Secret
			// that is not there yet only delays, never blocks.
			logPinDeferred(info, err)
		}
	}
	return nil
}

// wirePoolNotificationCallback sets up a notification callback on the
// connection pool so that whenever a new client is pooled for the given
// authenticated server, OnNotification is wired to listen for
// capability-change notifications, and a recovered MCP session re-lists the
// session (observeSessionRecovery).
func (a *AggregatorServer) wirePoolNotificationCallback(serverName string) {
	if a.connPool == nil {
		return
	}
	a.connPool.SetNotificationCallback(serverName, func(sessionID string, client MCPClient) {
		client.OnNotification(func(notif mcp.JSONRPCNotification) {
			if isCapabilityNotification(notif.Method) {
				a.handleSessionCapabilityChanged(serverName, sessionID, client)
			}
		})
		a.observeSessionRecovery(serverName, sessionID, client)
	})
}

// GetRegistry returns the server registry for direct access to backend server information.
//
// This method provides access to the underlying registry for advanced operations
// such as inspecting server status, accessing raw capabilities, or performing
// administrative tasks. It should be used carefully to avoid disrupting the
// aggregator's normal operation.
//
// Returns the ServerRegistry instance managing all backend servers.
func (a *AggregatorServer) GetRegistry() *ServerRegistry {
	return a.registry
}

// monitorRegistryUpdates runs a background monitoring loop for registry changes.
//
// This method continuously monitors the registry for changes (server registrations,
// deregistrations, or capability updates) and triggers appropriate responses:
//   - Updates the aggregator's exposed capabilities
//   - Publishes tool update events to notify dependent managers
//   - Maintains synchronization between backend servers and the aggregated interface
//
// The monitoring continues until the server's context is cancelled during shutdown.
// This method is designed to run as a background goroutine.
func (a *AggregatorServer) monitorRegistryUpdates() {
	defer a.wg.Done()

	updateChan := a.registry.GetUpdateChannel()

	for {
		select {
		case <-a.ctx.Done():
			return
		case <-updateChan:
			// Update server capabilities based on registered servers
			a.updateCapabilities()

			// Publish tool update event to trigger refresh in dependent managers
			a.publishToolUpdateEvent()
		}
	}
}

// runSSOTrackerCleanup periodically removes expired SSO failure entries.
func (a *AggregatorServer) runSSOTrackerCleanup() {
	defer a.wg.Done()
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-a.ctx.Done():
			return
		case <-ticker.C:
			a.ssoTracker.CleanupExpired()
		}
	}
}

// publishToolUpdateEvent publishes a tool update event to notify dependent managers.
//
// This method creates and publishes an event containing the current set of available
// tools, notifying subscribers that the tool landscape has changed. This ensures
// system-wide consistency when tools become available or unavailable.
//
// The event uses "aggregator" as the server name since it represents the aggregated
// view of all tools from multiple sources.
func (a *AggregatorServer) publishToolUpdateEvent() {
	// Get current tool inventory from all sources
	tools := a.GetAvailableTools()

	// Create and publish the tool update event
	event := api.ToolUpdateEvent{
		Type:       "tools_updated",
		ServerName: "aggregator", // Use aggregator as the source since it aggregates all tools
		Tools:      tools,
		Timestamp:  time.Now(),
	}

	// Publish the event to notify all subscribers of the new tool inventory
	api.PublishToolUpdateEvent(event)

	logging.DebugWithAttrs("Aggregator", "Published tool update event",
		slog.Int("tools", len(tools)))
}

// updateCapabilities performs a comprehensive update of the aggregator's exposed capabilities.
//
// This method is the core of the aggregator's dynamic capability management. It:
//  1. Collects all available items from backend servers and core providers
//  2. Removes capabilities that are no longer available (cleanup)
//  3. Adds new capabilities that have become available
//  4. Updates the MCP server's advertised capabilities
//  5. Publishes events to notify dependent components
//
// The update process is designed to be efficient and minimize disruption to active
// connections. Items are added and removed in batches where possible, and the
// operation is thread-safe for concurrent access.
//
// This method is called:
//   - During server startup for initial capability discovery
//   - When backend servers are registered or deregistered
//   - When tool update events are received from core components
//
// The core catalogue every session lists (coreCatalogue) is not touched here:
// it depends on the tool providers alone, not on which backend servers are
// registered, and a rebuild is a list of every workflow definition. Only a
// workflow definition change invalidates it (UpdateCapabilities).
func (a *AggregatorServer) updateCapabilities() {
	a.mu.RLock()
	if a.mcpServer == nil {
		a.mu.RUnlock()
		return
	}
	a.mu.RUnlock()

	logging.Debug("Aggregator", "Updating capabilities dynamically")

	// Collect meta-tools once and pass to both remove/add to avoid
	// redundant createToolsFromProviders calls.
	metaTools := a.createToolsFromProviders()

	a.removeObsoleteMetaTools(metaTools)
	a.addNewMetaTools(metaTools)

	// Log summary of current capabilities
	servers := a.registry.GetAllServers()
	a.logCapabilitiesSummary(servers)

	// Publish tool update event to notify all subscribers when the tool inventory changes
	a.publishToolUpdateEvent()
}

// removeObsoleteMetaTools removes meta-tools that are no longer provided.
// Downstream server tools are not registered on the MCP server; they are
// accessed through the call_tool meta-tool.
func (a *AggregatorServer) removeObsoleteMetaTools(metaTools []mcpserver.ServerTool) {
	currentTools := make(map[string]struct{}, len(metaTools))
	for _, tool := range metaTools {
		currentTools[tool.Tool.Name] = struct{}{}
	}

	obsolete := a.toolManager.getInactiveItems(currentTools)
	if len(obsolete) > 0 {
		logging.DebugWithAttrs("Aggregator", "Removing obsolete meta-tools",
			slog.Int("count", len(obsolete)), slog.Any("tools", obsolete))
		a.mcpServer.DeleteTools(obsolete...)
		a.toolManager.removeItems(obsolete)
	}
}

// addNewMetaTools registers meta-tools from core muster components on the MCP server.
//
// Only meta-tools (list_tools, call_tool, etc.) are registered on the MCP server.
// Downstream server tools are NOT registered -- they are accessed exclusively
// through the call_tool meta-tool which routes via CallToolInternal -> ServerRegistry.
//
// Only genuinely new tools (not already tracked by toolManager) are added to
// the MCP server. This prevents spurious tools/list_changed notifications that
// the mcp-go library sends automatically on every AddTools call.
func (a *AggregatorServer) addNewMetaTools(metaTools []mcpserver.ServerTool) {
	var newTools []mcpserver.ServerTool
	for _, tool := range metaTools {
		if !a.toolManager.isActive(tool.Tool.Name) {
			newTools = append(newTools, tool)
		}
	}

	if len(newTools) > 0 {
		logging.DebugWithAttrs("Aggregator", "Adding new meta-tools in batch",
			slog.Int("count", len(newTools)))
		a.mcpServer.AddTools(newTools...)
		for _, tool := range newTools {
			a.toolManager.track(tool.Tool.Name)
		}
	}
}

// logCapabilitiesSummary logs a comprehensive summary of current capabilities.
//
// This method provides diagnostic information about the current state of the
// aggregator by counting and logging the total number of tools, resources,
// and prompts available from all connected backend servers.
//
// The summary helps with:
//   - Monitoring aggregator health and functionality
//   - Debugging capability discovery issues
//   - Understanding the current tool landscape
//
// Args:
//   - servers: Map of all registered backend servers for capability counting
func (a *AggregatorServer) logCapabilitiesSummary(servers map[string]*ServerInfo) {
	toolCount := 0
	resourceCount := 0
	promptCount := 0

	for _, info := range servers {
		if info.IsConnected() {
			info.mu.RLock()
			toolCount += len(info.Tools)
			resourceCount += len(info.Resources)
			promptCount += len(info.Prompts)
			info.mu.RUnlock()
		}
	}

	logging.DebugWithAttrs("Aggregator", "Updated capabilities",
		slog.Int("tools", toolCount), slog.Int("resources", resourceCount), slog.Int("prompts", promptCount))
}

// createHTTPMux creates an HTTP mux that routes to both MCP and OAuth handlers.
// This allows the aggregator to serve both MCP protocol traffic and OAuth callbacks
// on the same port.
//
// If OAuth server protection is enabled (OAuthServer.Enabled), the MCP handler is
// wrapped with OAuth ValidateToken middleware, requiring valid access tokens for
// all MCP requests.
//
// Every request carries a request ID (security.RequestIDMiddleware): a valid
// inbound X-Request-ID is kept, otherwise one is generated. mcp-oauth's audit
// events record it as request_id.
//
// Returns an error if OAuth is enabled but cannot be initialized (security requirement).
func (a *AggregatorServer) createHTTPMux(mcpHandler http.Handler) (http.Handler, error) {
	// Check if OAuth server protection is enabled
	if a.config.OAuthServer.Enabled && a.config.OAuthServer.Config != nil {
		mux, err := a.createOAuthProtectedMux(mcpHandler)
		if err != nil {
			return nil, err
		}
		return security.RequestIDMiddleware(a.refuseUntrustedOrigins(tracedMux(mux))), nil
	}

	// Standard mux without OAuth server protection
	warnUnauthenticatedListener(a.config.Host)
	return security.RequestIDMiddleware(a.refuseUntrustedOrigins(tracedMux(a.createStandardMux(mcpHandler)))), nil
}

// createStandardMux creates a standard HTTP mux without OAuth server protection.
// This is used when OAuth server protection is disabled.
//
// Since there is no OAuth middleware to set session/subject in context, this
// injects stdioDefaultUser as the subject (same as stdio transport). Such a
// muster serves one person: see getSessionIDFromContext.
func (a *AggregatorServer) createStandardMux(mcpHandler http.Handler) http.Handler {
	mux := http.NewServeMux()

	// Liveness (/health) and readiness (/readyz) probes
	healthOK := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}
	mux.HandleFunc("/health", healthOK)
	mux.HandleFunc("/readyz", healthOK)

	// Check if OAuth proxy is enabled and mount OAuth-related handlers (for downstream auth)
	oauthHandler := api.GetOAuthHandler()
	if oauthHandler != nil && oauthHandler.IsEnabled() {
		// Mount the OAuth callback handler
		callbackPath := oauthHandler.GetCallbackPath()
		if callbackPath != "" {
			mux.Handle(callbackPath, oauthHandler.GetHTTPHandler())
			logging.InfoWithAttrs("Aggregator", "Mounted OAuth callback handler",
				slog.String("path", callbackPath))
			// The callback of the servers outside muster's namespace, one
			// redirect URI per namespace.
			mux.Handle(config.OAuthProxyNamespaceCallbackPattern, oauthHandler.GetHTTPHandler())
		}

		startPath := oauthHandler.GetStartPath()
		if startPath != "" {
			mux.HandleFunc(startPath, oauthHandler.GetStartHandler())
			logging.InfoWithAttrs("Aggregator", "Mounted OAuth start handler",
				slog.String("path", startPath))
		}

		api.MountClientIDMetadataDocuments(mux, oauthHandler)
	}

	// Without OAuth, there is no ValidateToken middleware to set session/subject.
	// Inject stdioDefaultUser as the subject so downstream-auth flows
	// (core_auth_login) have a user key, and as the session key of requests
	// that carry no MCP transport session (2026-07-28). See
	// getSessionIDFromContext.
	// Servers that don't require session auth never use this — they go through the global client.
	defaultUserMCPHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := api.WithSubject(r.Context(), stdioDefaultUser)
		ctx = api.WithSessionID(ctx, stdioDefaultUser)
		mcpHandler.ServeHTTP(w, r.WithContext(ctx))
	})

	mux.Handle("/", defaultUserMCPHandler)

	return mux
}

// registerSubjectRoutes registers the endpoints that act as the person the
// bearer names, each behind the OAuth server's ValidateTokenWithSubject.
func (a *AggregatorServer) registerSubjectRoutes(mux *http.ServeMux, oauthHTTPServer oauthServer) error {
	authenticate := oauthHTTPServer.ValidateTokenWithSubject
	mux.Handle("DELETE /user-tokens", authenticate(http.HandlerFunc(a.handleUserTokensDeletion)))
	mux.Handle("DELETE /auth/{server}", authenticate(http.HandlerFunc(a.handleAuthServerDeletion)))
	return a.registerSessionBindingRoutes(mux, authenticate)
}

// createOAuthProtectedMux creates an HTTP mux with OAuth 2.1 protection.
// All MCP endpoints are protected by the ValidateToken middleware.
//
// SECURITY: This function returns an error instead of silently falling back to
// an unprotected mux. When OAuth is enabled, authentication MUST work - running
// without authentication is a security vulnerability.
func (a *AggregatorServer) createOAuthProtectedMux(mcpHandler http.Handler) (http.Handler, error) {
	// Import the config type and create OAuth HTTP server
	cfg, ok := a.config.OAuthServer.Config.(config.OAuthServerConfig)
	if !ok {
		return nil, fmt.Errorf("invalid OAuth server config type: expected OAuthServerConfig")
	}

	if cfg.Delegation.ActorTokenFile != "" {
		api.RegisterDelegationExchange(a)
	}

	var oauthHTTPServer oauthServer
	var browserIdentity api.BrowserIdentity
	var sessionSubjects api.SessionSubjectResolver
	inner, err := server.NewOAuthHTTPServer(cfg, mcpHandler, a.config.Debug, a.ssoLifecycleOptions()...)
	if err != nil {
		logging.Warn("Aggregator", "OIDC discovery failed at startup, starting in degraded mode (OAuth unavailable until Dex recovers): %v", err)
		lazy := server.NewLazyOAuthHTTPServer(a.ctx, cfg, mcpHandler, a.config.Debug, a.ssoLifecycleOptions()...)
		oauthHTTPServer, browserIdentity, sessionSubjects = lazy, lazy, lazy
	} else {
		oauthHTTPServer, browserIdentity, sessionSubjects = inner, inner, inner
	}
	// The OAuth proxy start endpoint checks with it that the person signing
	// in to a server is the person the sign-in was started for.
	api.RegisterBrowserIdentity(browserIdentity)
	// The token broker releases a grant by the subject it was filed under.
	api.RegisterSessionSubjectResolver(sessionSubjects)

	// Store the OAuth HTTP server for cleanup during shutdown
	a.oauthHTTPServer = oauthHTTPServer

	onAuthenticated := a.onRequestAuthenticated
	oauthHTTPServer.SetOnAuthenticated(onAuthenticated)

	logging.InfoWithAttrs("Aggregator", "OAuth 2.1 server protection enabled",
		slog.String("baseURL", cfg.BaseURL))

	oauthMux := oauthHTTPServer.CreateMux()
	outerMux := http.NewServeMux()

	// Unauthenticated health check so Kubernetes liveness/readiness probes work
	// regardless of OAuth configuration.
	outerMux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})

	if err := a.registerSubjectRoutes(outerMux, oauthHTTPServer); err != nil {
		return nil, err
	}
	a.registerApprovalPage(outerMux, cfg.BaseURL, oauthHTTPServer.ValidateTokenWithSubject)
	metadataConfiguration := oauth.ServerConfig{Issuer: cfg.BaseURL, ResourceIdentifier: cfg.ResourceIdentifier}
	challenge := fmt.Sprintf(`Bearer resource_metadata=%q`, metadataConfiguration.ProtectedResourceMetadataEndpoint())
	if err := a.registerActorBearerRoutes(outerMux, mcpHandler, oauthMux, onAuthenticated, challenge); err != nil {
		return nil, err
	}

	outerMux.Handle("/", oauthMux)

	return outerMux, nil
}

// ssoLifecycleOptions returns the mcp-oauth options that drive aggregator-side
// SSO setup from token-family lifecycle events.
func (a *AggregatorServer) ssoLifecycleOptions() []oauth.ServerOption {
	return []oauth.ServerOption{
		oauth.WithSessionCreationHandler(func(_ context.Context, userID, familyID string, token *oauth2.Token) {
			a.onSessionCreated(userID, familyID, token)
		}),
		// An upstream refresh with no ID token signals a broken refresh chain
		// (Dex obtained new tokens but the id_token was dropped); evict SSO
		// connections to stop mcp-go retrying with stale credentials.
		oauth.WithTokenRefreshHandler(func(ctx context.Context, userID, familyID string, newToken *oauth2.Token) {
			idToken := oauthserver.ExtractIDToken(newToken)
			if idToken == "" {
				a.handleUpstreamRefreshFailure(familyID, userID, "TokenRefreshHandler: refreshed token has no ID token")
				return
			}
			a.storeIDTokenForSSO(familyID, userID, idToken)
			logging.DebugWithAttrs("Aggregator", "Stored refreshed ID token via TokenRefreshHandler",
				slog.String("familyID", logging.TruncateIdentifier(familyID)))
		}),
		oauth.WithSessionRevocationHandler(func(ctx context.Context, userID, familyID string) {
			a.tearDownSession(ctx, familyID)
			if oauthHandler := api.GetOAuthHandler(); oauthHandler != nil && oauthHandler.IsEnabled() {
				oauthHandler.DeleteTokensBySession(familyID)
			}
			logging.InfoWithAttrs("Aggregator", "Cleaned up session state for revoked session",
				slog.String("familyID", logging.TruncateIdentifier(familyID)),
				slog.String("userID", logging.TruncateIdentifier(userID)))
		}),
	}
}

// GetEndpoint returns the aggregator's primary endpoint URL based on the configured transport.
//
// The endpoint format varies by transport type:
//   - SSE: http://host:port/sse (Server-Sent Events endpoint)
//   - Streamable HTTP: http://host:port/mcp (default HTTP streaming path)
//   - Stdio: "stdio" (indicates standard I/O communication)
//
// This endpoint can be used by MCP clients to connect to the aggregator and
// access all aggregated capabilities from backend servers.
//
// Returns the endpoint URL as a string, or "stdio" for standard I/O transport.
func (a *AggregatorServer) GetEndpoint() string {
	a.mu.RLock()
	defer a.mu.RUnlock()

	switch a.config.Transport {
	case config.MCPTransportSSE:
		return fmt.Sprintf("http://%s:%d/sse", a.config.Host, a.config.Port)
	case config.MCPTransportStreamableHTTP:
		return fmt.Sprintf("http://%s:%d/mcp", a.config.Host, a.config.Port) // Default path for streamable
	case config.MCPTransportStdio:
		return "stdio"
	default:
		// Default to streamable-http endpoint
		return fmt.Sprintf("http://%s:%d/mcp", a.config.Host, a.config.Port)
	}
}

// GetTools returns all available tools from all sources with intelligent name prefixing.
//
// This method aggregates tools from all registered backend servers, applying
// smart prefixing to avoid name conflicts. The prefixing is only applied when
// conflicts would otherwise occur, following the pattern:
// {muster_prefix}_{server_prefix}_{original_name}
//
// Note: This returns the global tool view. For session-specific tool visibility,
// use GetToolsForSession instead.
//
// Returns a slice of MCP tools ready for client consumption.
func (a *AggregatorServer) GetTools() []mcp.Tool {
	return a.registry.GetAllTools()
}

// GetToolsForSession returns a session-specific view of all available tools.
// For OAuth servers, tools are read from the CapabilityStore keyed by session
// ID, re-listed first when they predate a change seen on their server
// (sessionView). For non-OAuth servers, tools are read from ServerInfo (same
// as GetAllTools).
//
// A server the caller of ctx may not see contributes nothing (visibility.go).
func (a *AggregatorServer) GetToolsForSession(ctx context.Context, sessionID string, wait readyWait) []mcp.Tool {
	return a.registry.toolsForSessionView(a.sessionView(ctx, sessionID, wait), seesFunc(api.CallerVisibility(ctx)), !api.UsesCatalogueSnapshot(ctx))
}

// GetResourcesForSession returns a session-specific view of all available resources.
// For OAuth servers, resources are read from the CapabilityStore keyed by session ID.
func (a *AggregatorServer) GetResourcesForSession(ctx context.Context, sessionID string, wait readyWait) []api.ResourceOrigin {
	return seenResources(api.CallerVisibility(ctx), a.registry.ResourcesForSessionView(a.sessionView(ctx, sessionID, wait)))
}

// GetPromptsForSession returns a session-specific view of all available prompts.
// For OAuth servers, prompts are read from the CapabilityStore keyed by session ID.
func (a *AggregatorServer) GetPromptsForSession(ctx context.Context, sessionID string, wait readyWait) []api.PromptOrigin {
	return seenPrompts(api.CallerVisibility(ctx), a.registry.PromptsForSessionView(a.sessionView(ctx, sessionID, wait)))
}

// sessionToolFilter is the WithToolFilter callback for MCP tools/list.
//
// This filter ensures that MCP tools/list only returns the meta-tools
// (list_tools, call_tool, etc.) -- NOT downstream server tools. Downstream
// tools are accessible exclusively through the call_tool meta-tool, which
// routes through CallToolInternal -> ServerRegistry.
//
// This prevents the client from seeing 200+ tools and receiving constant
// tools/list_changed notifications as SSO connections are established.
func (a *AggregatorServer) sessionToolFilter(ctx context.Context, _ []mcp.Tool) []mcp.Tool {
	subject := getUserSubjectFromContext(ctx)

	// Track subject -> MCP session mapping for targeted notifications.
	// Skip tracking when subject is empty to avoid polluting the session map.
	if subject != "" {
		if session := mcpserver.ClientSessionFromContext(ctx); session != nil {
			a.subjectSessions.Track(subject, session.SessionID())
		}
		// Also record the OAuth session ID (token family) so the admin UI
		// can enumerate live sessions that haven't touched the cap store yet.
		if oauthSessionID := getSessionIDFromContext(ctx); oauthSessionID != "" {
			a.subjectSessions.TrackOAuth(subject, oauthSessionID)
		}
	}

	// Only return meta-tools -- downstream tools are accessed via call_tool
	coreServerTools := a.createToolsFromProviders()
	allTools := make([]mcp.Tool, 0, len(coreServerTools))
	for _, serverTool := range coreServerTools {
		allTools = append(allTools, serverTool.Tool)
	}

	logging.InfoWithAttrs("MCP-Protocol", "sessionToolFilter: returning meta-tools",
		slog.Int("toolCount", len(allTools)),
		slog.String("subject", logging.TruncateIdentifier(subject)),
		logging.TransportSessionID(getTransportSessionID(ctx)))

	return allTools
}

// GetResources returns all available resources from all registered backend servers.
//
// This method aggregates resources from all connected backend servers, applying
// appropriate URI prefixing to avoid conflicts. Resources maintain their original
// functionality while being properly namespaced within the aggregated environment.
//
// Returns a slice of MCP resources ready for client access.
func (a *AggregatorServer) GetResources() []mcp.Resource {
	return a.registry.GetAllResources()
}

// GetPrompts returns all available prompts from all sources with intelligent name prefixing.
//
// This method aggregates prompts from all registered backend servers, applying
// smart prefixing similar to tools to avoid name conflicts. The prefixing ensures
// that prompts from different servers can coexist without naming collisions.
//
// Returns a slice of MCP prompts ready for client consumption.
func (a *AggregatorServer) GetPrompts() []mcp.Prompt {
	return a.registry.GetAllPrompts()
}

// CallToolInternal provides internal tool calling capability for muster components.
//
// This method allows internal muster components to execute tools through the
// aggregator without going through the external MCP protocol. It supports both:
//   - Tools from registered backend servers (resolved through the registry)
//   - Core tools from muster components (called directly through providers)
//
// The method performs intelligent tool resolution:
//  1. First attempts to resolve the tool through the server registry
//  2. If not found, checks if it's a core tool by name pattern
//  3. Routes the call to the appropriate handler based on tool type
//
// This internal calling mechanism is essential for:
//   - Inter-component communication within muster
//   - Workflow execution that needs to call other tools
//   - Administrative operations that require tool access
//
// Args:
//   - ctx: Context for the tool execution
//   - toolName: Name of the tool to execute (may be prefixed)
//   - args: Arguments to pass to the tool as key-value pairs
//
// Returns the tool execution result or an error if the tool cannot be found or executed.
func (a *AggregatorServer) CallToolInternal(ctx context.Context, toolName string, args map[string]any) (res *mcp.CallToolResult, err error) {
	logging.DebugWithAttrs("Aggregator", "CallToolInternal called",
		slog.String("tool", toolName))

	wait := a.startReadyWait()
	sub := getUserSubjectFromContext(ctx)
	sessionID := getSessionIDFromContext(ctx)

	// Every call made as an organization principal, a workflow's steps and
	// muster's own runs included, stays within what the principal may do.
	if p, ok := api.OrganizationPrincipalFromContext(ctx); ok {
		if err := a.refuseForPrincipal(ctx, p, toolName, args); err != nil {
			return nil, err
		}
	}

	// A session whose servers are still connecting (its fan-out runs in the
	// background) cannot resolve a tool of theirs yet: hold the call for the
	// servers that could own the name, and only those.
	a.awaitToolOwnersBootstrap(ctx, sessionID, toolName, args, wait)

	// Family-grouped tools carry a required routing parameter selecting which
	// instance handles the call. When the target is family-grouped, strip the
	// parameter from the forwarded args so the backend sees its native schema
	// and use it to resolve the routing target precisely (any error here is
	// surfaced directly — an explicit-but-invalid server must not silently
	// fall back to legacy single-server resolution). For non-family tools
	// (including core tools that legitimately accept "server" as a regular
	// argument), the value is passed through untouched.
	if a.isFamilyToolForSession(ctx, toolName, args, sessionID, sub, wait) {
		instanceArg := a.registry.FamilyInstanceArgFor(toolName)
		explicitServer, _ := args[instanceArg].(string)
		if explicitServer == "" {
			providers := seenNames(api.CallerVisibility(ctx), a.registry.GetToolServerNames(toolName))
			sort.Strings(providers)
			return nil, fmt.Errorf("tool %s is provided by a family on servers %s; the %q parameter is required",
				toolName, strings.Join(providers, ", "), instanceArg)
		}
		forwarded := make(map[string]any, len(args)-1)
		for k, v := range args {
			if k != instanceArg {
				forwarded[k] = v
			}
		}
		originalName, resolveErr := a.registry.ResolveToolNameForServer(toolName, explicitServer)
		if resolveErr != nil {
			if result, answered, err := a.answerSignedOutOwner(ctx, toolName, args, wait); answered {
				return result, err
			}
			return nil, resolveErr
		}
		return a.dispatchResolvedTool(ctx, toolName, explicitServer, originalName, forwarded, sessionID, sub)
	}

	serverName, originalName, err := a.registry.ResolveToolName(toolName)
	if err == nil {
		logging.DebugWithAttrs("Aggregator", "Tool found in registry",
			slog.String("tool", toolName), slog.String("server", serverName), slog.String("original", originalName))
		return a.dispatchResolvedTool(ctx, toolName, serverName, originalName, args, sessionID, sub)
	}

	logging.DebugWithAttrs("Aggregator", "Tool not found in registry, checking capability cache",
		slog.String("tool", toolName), slog.String("error", err.Error()))

	if sessionID != "" {
		sessionServerName, originalName, sessionErr := a.resolveUserTool(sessionID, toolName)
		if sessionErr != nil && sub != "" && !a.isCoreToolByName(toolName) {
			// The tool may belong to a server the session has not connected
			// yet: an SSO server its fan-out did not cover, or one the person
			// already holds a subject-scoped grant for (a restart with the
			// grant persisted, a fresh CLI session). Connecting now fills the
			// capability cache the lookup above reads from, so the session's
			// first call resolves as its first listing would.
			if a.connectToolOwnersOnCall(ctx, sessionID, sub, toolName, args, wait) > 0 {
				sessionServerName, originalName, sessionErr = a.resolveUserTool(sessionID, toolName)
			}
		}
		if view := api.CallerVisibility(ctx); sessionErr == nil && !view.Sees(sessionServerName) {
			return nil, hiddenServerError(view, "tool not found: "+toolName)
		}
		if sessionErr == nil {
			args, answer, gateErr := a.gateServerTool(ctx, toolName, sessionServerName, originalName, args)
			if gateErr != nil || answer != nil {
				return answer, gateErr
			}
			logging.DebugWithAttrs("Aggregator", "Tool found in capability cache",
				slog.String("tool", toolName), slog.String("server", sessionServerName))
			start := time.Now()
			ctx := observability.AnnotateDownstreamCall(ctx, sessionServerName, toolName, originalName)
			ctx, err := prepareBackendCall(ctx, sessionServerName, originalName)
			var res *mcp.CallToolResult
			if err == nil {
				res, err = a.callToolWithTokenExchangeRetry(ctx, sessionServerName, originalName, args, sessionID, sub)
				res, err = answerBackendElicitation(ctx, sessionServerName, originalName, res, err)
			}
			a.finishDispatch(ctx, sessionServerName, toolName, start, res, err)
			return res, err
		}
	}

	logging.DebugWithAttrs("Aggregator", "Tool not found in registry or cache, checking core tools",
		slog.String("tool", toolName))

	// If not found in registry or session, check if it's a core tool by name pattern
	// This avoids the deadlock that can occur when calling createToolsFromProviders()
	// during workflow execution
	if a.isCoreToolByName(toolName) {
		logging.DebugWithAttrs("Aggregator", "Tool matches core tool pattern, calling directly",
			slog.String("tool", toolName))
		return a.callCoreToolDirectly(ctx, toolName, args)
	}

	logging.DebugWithAttrs("Aggregator", "Tool not found in registry, session, or core tools",
		slog.String("tool", toolName))
	if err := a.refusePrincipalServerOwner(ctx, toolName, args); err != nil {
		return nil, err
	}
	// The servers that could own the name are still connecting past the
	// call's Server ready wait: the call is retried, not refused as unknown.
	if wait.bounded() {
		if owner, connecting := a.ConnectingOwnerOf(ctx, toolName, args); connecting {
			return nil, &api.ServerConnectingError{Server: owner}
		}
	}
	if result, answered, err := a.answerSignedOutOwner(ctx, toolName, args, wait); answered {
		return result, err
	}
	if family := a.registry.FamilyOfExposedName(toolName); family != "" {
		return nil, a.familyToolUnavailableError(ctx, toolName, family, sessionID)
	}
	// A caller who sees no server is told why.
	return nil, unseenError(api.CallerVisibility(ctx), "tool not found: "+toolName)
}

// signInRetriedKey marks a call routed again after its sign-in answer
// connected the session, so the second routing never answers again.
type signInRetriedKey struct{}

// answerSignedOutOwner answers a call no tool the session holds resolves,
// when the server the call would be routed to awaits the session's sign-in:
// a session that never connected to the server holds none of its tools, so
// the name resolves to nothing, but the registry's declarations still name
// the server. The answer is its auth_required challenge. When a stored grant
// connects the session instead, the call is routed again, now that the
// server's tools are listed. answered is false when no signed-out server
// owns the call.
func (a *AggregatorServer) answerSignedOutOwner(ctx context.Context, toolName string, args map[string]any, wait readyWait) (*mcp.CallToolResult, bool, error) {
	if ctx.Value(signInRetriedKey{}) != nil {
		return nil, false, nil
	}
	owner, ok := a.SignedOutOwnerOf(ctx, toolName, args)
	if !ok {
		return nil, false, nil
	}
	result, connected, err := a.AnswerSignIn(ctx, owner.Name)
	if err != nil || !connected {
		return result, true, err
	}
	a.GetToolsForSession(ctx, getSessionIDFromContext(ctx), wait)
	result, err = a.CallToolInternal(context.WithValue(ctx, signInRetriedKey{}, true), toolName, args)
	return result, true, err
}

// isFamilyToolForSession reports whether toolName is family-grouped, filling
// the family routing index from the calling session's view first when the
// index does not know the name yet.
//
// The index is process-global and in memory, written as a side effect of
// assembling a tool listing. Tools of members that require per-session
// authentication are skipped by the global listing, so they enter the index
// only when a session that is authenticated to them runs list_tools. A session
// that never listed -- or that listed before a muster restart emptied the
// index -- would otherwise be told "tool not found" for a family tool its
// cached capabilities and its tokens still cover (#1204). So when the name
// lies in a declared family's name space, the session's view is assembled the
// way list_tools assembles it, connecting the session to the members that
// could own the name first when that alone does not resolve it, as the
// per-server path in CallToolInternal does.
func (a *AggregatorServer) isFamilyToolForSession(ctx context.Context, toolName string, args map[string]any, sessionID, sub string, wait readyWait) bool {
	if a.registry.IsFamilyTool(toolName) {
		return true
	}
	if sessionID == "" || a.registry.FamilyOfExposedName(toolName) == "" {
		return false
	}
	a.GetToolsForSession(ctx, sessionID, wait)
	if !a.registry.IsFamilyTool(toolName) && sub != "" && a.connectToolOwnersOnCall(ctx, sessionID, sub, toolName, args, wait) > 0 {
		a.GetToolsForSession(ctx, sessionID, wait)
	}
	resolved := a.registry.IsFamilyTool(toolName)
	logging.DebugWithAttrs("Aggregator", "Family routing rebuilt from the session's view on call",
		slog.String("tool", toolName),
		slog.Bool("resolved", resolved),
		slog.String("sessionID", logging.TruncateIdentifier(sessionID)))
	return resolved
}

// familyToolUnavailableError explains why a name in a declared family's name
// space could not be routed for the calling session: the session sees no
// member of the family at all (a missing sign-in), or the members it sees do
// not expose the tool under that name (a name the family does not have, or a
// tool that fell back to per-server names).
func (a *AggregatorServer) familyToolUnavailableError(ctx context.Context, toolName, family, sessionID string) error {
	members, visible := a.registry.FamilyMembersForSession(ctx, a.capabilityStore, sessionID, family)
	view := api.CallerVisibility(ctx)
	members, visible = seenNames(view, members), seenNames(view, visible)
	if len(members) == 0 {
		return unseenError(view, "tool not found: "+toolName)
	}
	if len(visible) > 0 {
		return fmt.Errorf("tool %s is not exposed under family %q by any member this session is connected to (%s)",
			toolName, family, strings.Join(visible, ", "))
	}
	hint := ""
	if slices.ContainsFunc(members, func(member string) bool {
		info, ok := a.registry.GetServerInfo(member)
		return ok && needsManualLogin(info)
	}) {
		hint = "; sign in to one with core_auth_login"
	}
	return fmt.Errorf("tool %s is in the name space of family %q, but this session is connected to none of its members (%s)%s",
		toolName, family, strings.Join(members, ", "), hint)
}

// dispatchResolvedTool routes a tool call to the backend server once the
// (serverName, originalName) pair has been resolved (either via the registry
// for solo tools or via ResolveToolNameForServer for family-grouped tools).
// It encapsulates the global-client vs. session-scoped vs. token-exchange
// branching that previously lived inline in CallToolInternal.
func (a *AggregatorServer) dispatchResolvedTool(ctx context.Context, toolName, serverName, originalName string, args map[string]any, sessionID, sub string) (res *mcp.CallToolResult, err error) {
	if view := api.CallerVisibility(ctx); !view.Sees(serverName) {
		return nil, hiddenServerError(view, "tool not found: "+toolName)
	}
	args, answer, err := a.gateServerTool(ctx, toolName, serverName, originalName, args)
	if err != nil || answer != nil {
		return answer, err
	}
	start := time.Now()
	defer func() { a.finishDispatch(ctx, serverName, toolName, start, res, err) }()
	// Runs before finishDispatch: a backend's input request is passed on
	// here, where the server it came from is known.
	defer func() { res, err = answerBackendElicitation(ctx, serverName, originalName, res, err) }()
	ctx = observability.AnnotateDownstreamCall(ctx, serverName, toolName, originalName)
	if ctx, err = prepareBackendCall(ctx, serverName, originalName); err != nil {
		return nil, err
	}
	serverInfo, exists := a.registry.GetServerInfo(serverName)
	if !exists || serverInfo == nil {
		if serverInfo, err = a.awaitServer(ctx, serverName); err != nil {
			return nil, err
		}
	}

	if err := principalServerAccessRefusal(ctx, serverInfo); err != nil {
		return nil, err
	}

	if !serverInfo.RequiresSessionAuth() && serverInfo.Client != nil {
		logging.DebugWithAttrs("Aggregator", "Using global client",
			slog.String("server", serverName))
		return a.callSharedTool(ctx, serverInfo.Client, serverName, originalName, args)
	}

	if serverInfo.RequiresSessionAuth() {
		if sessionID == "" {
			logging.WarnWithAttrs("Aggregator", "Tool requires auth but no session ID in context. "+
				"The OAuth middleware may not have propagated the session — check createAccessTokenInjectorMiddleware.",
				slog.String("tool", toolName),
				slog.String("server", serverName))
			return nil, fmt.Errorf("tool %s requires authentication but no session is available", toolName)
		}
		logging.DebugWithAttrs("Aggregator", "Server requires auth, trying on-demand client",
			slog.String("server", serverName), slog.String("sessionID", logging.TruncateIdentifier(sessionID)))
		return a.callToolWithTokenExchangeRetry(ctx, serverName, originalName, args, sessionID, sub)
	}

	if serverInfo.Client == nil {
		return nil, fmt.Errorf("server not connected: %s (status: %s)", serverName, serverInfo.GetStatus())
	}

	return a.callSharedTool(ctx, serverInfo.Client, serverName, originalName, args)
}

// callSharedTool calls a tool through a server's shared client. Arguments
// the backend refuses as invalid re-list the server first: the caller may
// have followed the schema of a process that is gone (refusedSharedArguments).
func (a *AggregatorServer) callSharedTool(ctx context.Context, client MCPClient, serverName, originalName string, args map[string]any) (*mcp.CallToolResult, error) {
	result, err := client.CallTool(ctx, originalName, args)
	if err != nil && invalidParams(err) {
		return nil, a.refusedSharedArguments(serverName, originalName, err)
	}
	return result, err
}

// isCoreToolByName checks if a tool name matches the pattern of core tools
// without needing to recreate the tool list (which can cause deadlocks)
func (a *AggregatorServer) isCoreToolByName(toolName string) bool {
	// Core tools have specific naming patterns based on their prefix
	coreToolPrefixes := []string{
		"core_workflow_",
		"core_service_",
		"core_config_",
		"core_mcpserver_",
		"core_approval_",
		"core_events",
		"core_auth_", // Authentication tools (core_auth_login, core_auth_logout)
		"workflow_",  // Direct workflow execution tools
	}

	for _, prefix := range coreToolPrefixes {
		if strings.HasPrefix(toolName, prefix) {
			return true
		}
	}

	return false
}

// callCoreToolDirectly routes core tool calls to the appropriate muster component providers.
//
// This method handles the execution of core muster tools that are not provided by
// external backend servers but rather by internal muster components. It performs
// intelligent routing based on tool name prefixes to determine which component
// should handle the tool execution.
//
// Tool Routing Logic:
//   - workflow_*: Routed to the workflow manager for workflow operations
//   - service_*: Routed to the service manager for service lifecycle operations
//   - config_*: Routed to the config manager for configuration operations
//   - mcpserver_*: Routed to the MCP server manager for MCP server operations
//
// The method removes the "core_" prefix from tool names before routing to ensure
// proper tool resolution within each component's tool provider interface.
//
// Args:
//   - ctx: Context for the tool execution
//   - toolName: Name of the core tool to execute (with core_ prefix)
//   - args: Arguments to pass to the tool as key-value pairs
//
// Returns the tool execution result converted to MCP format, or an error if
// no appropriate handler is found or execution fails.
//
// A core tool reaches no backend, so its dispatch line names no server; it
// is still one line per call, like a backend tool's.
func (a *AggregatorServer) callCoreToolDirectly(ctx context.Context, toolName string, args map[string]any) (res *mcp.CallToolResult, err error) {
	start := time.Now()
	defer func() { logDispatch(ctx, "", toolName, start, res, err) }()
	logging.DebugWithAttrs("Aggregator", "callCoreToolDirectly called",
		slog.String("tool", toolName))

	if refused := refusedCoreTool(toolName); refused != nil {
		return refused, nil
	}

	var answer *mcp.CallToolResult
	if isWorkflowRun(toolName) {
		ctx, args, answer, err = a.gateWorkflow(ctx, toolName, args)
	} else {
		requested, _ := args[resourceServerArg].(string)
		args, answer, err = a.gateCoreTool(ctx, toolName, args)
		if key, _ := args[resourceServerArg].(string); requested != "" && key != "" && key != requested {
			ctx = context.WithValue(ctx, authAliasApprovalKey{}, true)
		}
	}
	if err != nil || answer != nil {
		return answer, err
	}

	// Remove the core_ prefix to get the original tool name for routing
	originalToolName := strings.TrimPrefix(toolName, "core_")
	logging.DebugWithAttrs("Aggregator", "Original tool name after prefix removal",
		slog.String("tool", originalToolName))

	// Route to the appropriate provider based on tool name prefix
	switch {
	case strings.HasPrefix(originalToolName, "approval_"):
		provider := api.GetApprovalTools()
		if provider == nil {
			return nil, fmt.Errorf("approval tools are unavailable")
		}
		result, err := provider.ExecuteTool(ctx, originalToolName, args)
		if err != nil {
			return nil, err
		}
		return convertToMCPResult(result), nil
	case strings.HasPrefix(originalToolName, "workflow_"):
		// Workflow management and execution tools
		handler := api.GetWorkflow()
		if handler == nil {
			return nil, fmt.Errorf("workflow handler not available")
		}
		if provider, ok := handler.(api.ToolProvider); ok {
			// Check if this is a workflow management tool or a workflow execution tool
			isManagementTool := api.IsWorkflowManagementTool(originalToolName)

			if isManagementTool {
				// Use the original tool name for workflow management tools
				logging.DebugWithAttrs("Aggregator", "Calling workflow management tool directly",
					slog.String("tool", originalToolName))
				result, err := provider.ExecuteTool(ctx, originalToolName, args)
				if err != nil {
					return nil, err
				}
				return convertToMCPResult(result), nil
			} else {
				// This is a workflow execution tool - map workflow_ to action_
				actionToolName := strings.Replace(originalToolName, "workflow_", "action_", 1)
				logging.DebugWithAttrs("Aggregator", "Mapping workflow execution tool to action tool",
					slog.String("tool", originalToolName), slog.String("actionTool", actionToolName))
				result, err := provider.ExecuteTool(ctx, actionToolName, args)
				if err != nil {
					return nil, err
				}
				return convertToMCPResult(result), nil
			}
		}
		return nil, fmt.Errorf("workflow handler does not implement ToolProvider interface")

	case strings.HasPrefix(originalToolName, "service_"):
		// Service lifecycle management operations
		handler := api.GetServiceManager()
		if handler == nil {
			return nil, fmt.Errorf("service manager handler not available")
		}
		if provider, ok := handler.(api.ToolProvider); ok {
			result, err := provider.ExecuteTool(ctx, originalToolName, args)
			if err != nil {
				return nil, err
			}
			return convertToMCPResult(result), nil
		}
		return nil, fmt.Errorf("service manager does not implement ToolProvider interface")

	case strings.HasPrefix(originalToolName, "config_"):
		// Configuration management operations
		handler := api.GetConfigHandler()
		if handler == nil {
			return nil, fmt.Errorf("config handler not available")
		}
		if provider, ok := handler.(api.ToolProvider); ok {
			result, err := provider.ExecuteTool(ctx, originalToolName, args)
			if err != nil {
				return nil, err
			}
			return convertToMCPResult(result), nil
		}
		return nil, fmt.Errorf("config handler does not implement ToolProvider interface")

	case strings.HasPrefix(originalToolName, "mcpserver_"):
		// MCP server management operations
		handler := api.GetMCPServerManager()
		if handler == nil {
			return nil, fmt.Errorf("MCP server manager handler not available")
		}
		if provider, ok := handler.(api.ToolProvider); ok {
			result, err := provider.ExecuteTool(ctx, originalToolName, args)
			if err != nil {
				return nil, err
			}
			mcpResult := convertToMCPResult(result)

			if originalToolName == "mcpserver_list" {
				mcpResult = a.enrichServerList(ctx, mcpResult)
			}

			return mcpResult, nil
		}
		return nil, fmt.Errorf("MCP server manager does not implement ToolProvider interface")

	case originalToolName == "events":
		// Event management operations
		handler := api.GetEventManager()
		if handler == nil {
			return nil, fmt.Errorf("event manager handler not available")
		}
		if provider, ok := handler.(api.ToolProvider); ok {
			result, err := provider.ExecuteTool(ctx, originalToolName, args)
			if err != nil {
				return nil, err
			}
			// `follow` returns the events seen so far immediately (above) and
			// then streams subsequent events to this client as MCP
			// notifications, backed by a real watch. See startEventFollow.
			if follow, _ := args["follow"].(bool); follow {
				a.startEventFollow(ctx, eventFollowOptions(args))
			}
			return convertToMCPResult(result), nil
		}
		return nil, fmt.Errorf("event manager does not implement ToolProvider interface")

	case strings.HasPrefix(originalToolName, "auth_"):
		// Authentication operations (auth_login, auth_logout)
		authProvider := NewAuthToolProvider(a)
		result, err := authProvider.ExecuteTool(ctx, originalToolName, args)
		if err != nil {
			return nil, err
		}
		return convertToMCPResult(result), nil

	default:
		return nil, fmt.Errorf("no handler found for core tool: %s", originalToolName)
	}
}

// IsToolAvailable implements the ToolAvailabilityChecker interface.
//
// This method determines whether a specific tool is available through the aggregator,
// checking both external backend servers (via the registry) and core muster tools
// (via name pattern matching). It provides a unified way for other components to
// verify tool availability before attempting to use them.
//
// The check process:
//  1. Attempts to resolve the tool through the server registry
//  2. If unresolved because the tool is a family backed by more than one
//     provider (an intentional ambiguity error), treats it as available since
//     the family still exists; routing only needs the instance-selector arg
//  3. If still not found, checks if it matches core tool naming patterns
//  4. Returns true if found in any of these
//
// This method is used by:
//   - Workflow manager for validating workflow step tools
//   - Service class manager for tool availability validation
//
// Args:
//   - toolName: Name of the tool to check (may be prefixed)
//
// Returns true if the tool is available, false otherwise.
func (a *AggregatorServer) IsToolAvailable(toolName string) bool {
	// Check if the tool exists in any registered backend server
	_, _, err := a.registry.ResolveToolName(toolName)
	if err == nil {
		return true // Found in registry
	}

	// Family-grouped tools with more than one provider intentionally make
	// ResolveToolName return an ambiguity error: the instance-selector arg is
	// required only to route a call, not to determine that the tool exists.
	// The tool is still available as long as the family is registered (a family
	// bucket always has >= 1 provider). Treating the ambiguity error as
	// "missing" is the #761 regression.
	if a.registry.IsFamilyTool(toolName) {
		return true // Family tool with at least one provider
	}

	// Check if it's a core tool by name pattern (avoid deadlock)
	if a.isCoreToolByName(toolName) {
		return true // Found in core tools
	}

	return false // Not found anywhere
}

// MissingToolsForSession returns, from toolNames, the (deduplicated,
// input-ordered) subset that is not available for the calling session.
//
// Availability of family tools provided by SSO / auth-protected servers must be
// scoped to the calling session and must not depend on call ordering (#764):
//
//   - False negative: such servers are skipped by GetAllTools(), so their family
//     routing entries land in the process-global familyMappings index only as a
//     side effect of a prior GetAllToolsForSession() call. A check against that
//     index reported the tool missing until some session listed tools.
//   - False positive: that index is unioned across sessions and keyed only by
//     exposed tool name. Once any session lists tools, registry.IsFamilyTool
//     flips true process-wide, so a global check then reported the tool
//     available for every session — including ones that never authenticated to
//     the family.
//
// Both stem from resolving session-scoped tools against the process-global
// view. So when the context carries a session, that session's accessible tool
// set — hydrated from the CapabilityStore (keyed by subject / session) via
// GetToolsForSession — is authoritative for downstream (non-core) tools. The
// session set already includes every non-auth connected server's tools plus the
// family tools the caller has authenticated to, so it neither under- nor
// over-reports. Core / meta tools (core_*, workflow_*) are never session-scoped
// and resolve by name. Only when there is no session does availability fall
// back to the process-global view.
//
// The session tool set is resolved at most once per call (lazily, on the first
// non-core tool), so checking many tools does not rebuild it repeatedly.
func (a *AggregatorServer) MissingToolsForSession(ctx context.Context, toolNames []string) []string {
	wait := a.startReadyWait()
	sessionID := getSessionIDFromContext(ctx)
	hasSession := sessionID != ""

	var (
		sessionTools    map[string]struct{}
		sessionResolved bool
	)
	// build performs the (potentially store-backed) rebuild of the
	// session-scoped tool set. It is invoked at most once per call locally, and
	// — when the context carries a SessionToolMemo — at most once across every
	// availability check sharing that memo (e.g. all workflows in one list
	// request), removing the O(items) rebuild blow-up.
	build := func() map[string]struct{} {
		// Like a listing, availability counts the servers the session's start
		// connects: a workflow run right after a sign-in must not find its
		// tools missing while their servers are still connecting.
		a.awaitSessionBootstrap(ctx, sessionID, wait)
		tools := a.GetToolsForSession(ctx, sessionID, wait)
		set := make(map[string]struct{}, len(tools))
		for _, tool := range tools {
			set[tool.Name] = struct{}{}
		}
		return set
	}

	// resolveSessionTools lazily resolves the session-scoped tool set so the
	// rebuild happens only when a non-core tool actually needs it. If the
	// context carries a request-scoped memo, the set is resolved through it so
	// it is built once across the whole request; otherwise it is built once per
	// call (preserving prior behavior outside list requests).
	memo := api.SessionToolMemoFromContext(ctx)
	resolveSessionTools := func() map[string]struct{} {
		if sessionResolved {
			return sessionTools
		}
		sessionResolved = true
		if memo != nil {
			sessionTools = memo.Resolve(build)
		} else {
			sessionTools = build()
		}
		return sessionTools
	}

	var missing []string
	seen := make(map[string]struct{}, len(toolNames))
	for _, name := range toolNames {
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}

		// Core / meta tools are provided by muster itself and are available to
		// every session regardless of downstream auth, so they resolve by name
		// without consulting any session or backend state.
		if a.isCoreToolByName(name) {
			continue
		}

		if hasSession {
			// The session's accessible tool set is authoritative for downstream
			// tools: it neither depends on a prior list_tools (false negative)
			// nor leaks other sessions' family providers (false positive).
			if _, ok := resolveSessionTools()[name]; ok {
				continue
			}
			missing = append(missing, name)
			continue
		}

		// No session in context: fall back to the process-global view.
		if a.IsToolAvailable(name) {
			continue
		}
		missing = append(missing, name)
	}

	return missing
}

// GetAvailableTools implements the ToolAvailabilityChecker interface.
//
// This method returns a comprehensive list of all tools currently available
// through the aggregator, including both external tools from backend servers
// and core tools from muster components. The returned list represents the
// complete tool inventory that can be used by workflows, capabilities, and
// other muster components.
//
// The aggregation process:
//  1. Collects all tools from registered backend servers via the registry
//  2. Collects all core tools from muster component providers
//  3. Combines both lists into a unified tool inventory
//  4. Returns tool names (with appropriate prefixing applied)
//
// This method is used by:
//   - Workflow manager for populating available tool lists
//   - Service class manager for tool validation
//   - Administrative interfaces for tool discovery
//
// Returns a slice of tool names representing all available tools.
func (a *AggregatorServer) GetAvailableTools() []string {
	// Get tools from external servers via registry
	registryTools := a.registry.GetAllTools()

	// Get core tools by recreating them using the same logic as updateCapabilities
	coreTools := a.createToolsFromProviders()

	// Combine all tool names from both sources
	allToolNames := make([]string, 0, len(registryTools)+len(coreTools))

	// Add tool names from registered backend servers
	for _, tool := range registryTools {
		allToolNames = append(allToolNames, tool.Name)
	}

	// Add tool names from core muster components
	for _, tool := range coreTools {
		allToolNames = append(allToolNames, tool.Tool.Name)
	}

	return allToolNames
}

// ServerHasTools reports whether the server registered under name lists at
// least one tool in the registry. A server registered pending a sign-in
// lists none, and neither does one whose capability fetch has not landed yet.
func (a *AggregatorServer) ServerHasTools(name string) bool {
	info, exists := a.registry.GetServerInfo(name)
	if !exists {
		return false
	}
	if info.RequiresSessionAuth() {
		return false
	}
	info.mu.RLock()
	defer info.mu.RUnlock()
	return len(info.Tools) > 0
}

// UpdateCapabilities tells the aggregator that a workflow definition -- a
// workflow_<name> tool -- was created, changed or deleted. It is called by
// the workflow tools and by the workflow reconciler (for a Workflow resource
// applied or deleted outside muster's tools).
//
// The core catalogue every session lists is invalidated, so the next
// meta-tool call is served a catalogue built after the change; then the
// same comprehensive capability update as the internal method runs. The
// method is thread-safe and can be called concurrently.
func (a *AggregatorServer) UpdateCapabilities() {
	a.core.invalidate()
	a.updateCapabilities()
}

// OnToolsUpdated implements the ToolUpdateSubscriber interface for handling tool change events.
//
// This method responds to tool update events from other muster components,
// particularly the workflow manager, to maintain synchronization of the
// aggregator's exposed capabilities with the current tool landscape.
//
// Event Processing:
//   - Filters events to focus on workflow-related tool changes
//   - Triggers capability refresh for workflow tool updates
//   - Uses asynchronous processing with a small delay to avoid mutex conflicts
//   - Logs all received events for debugging and monitoring
//
// The asynchronous processing pattern ensures that:
//   - The event publisher (workflow manager) doesn't block waiting for aggregator updates
//   - Mutex conflicts are avoided by allowing the publisher to complete first
//   - Capability updates happen promptly but safely
//
// Args:
//   - event: Tool update event containing change information, tool lists, and metadata
//
// The method processes events selectively, focusing on workflow manager events
// that indicate changes to workflow-based tools.
func (a *AggregatorServer) OnToolsUpdated(event api.ToolUpdateEvent) {
	logging.InfoWithAttrs("Aggregator", "Received tool update event",
		slog.String("type", event.Type),
		slog.String("server", event.ServerName),
		slog.Int("tools", len(event.Tools)))

	// Handle workflow tool updates by refreshing capabilities
	if event.ServerName == "workflow-manager" && strings.HasPrefix(event.Type, "workflow_") {
		logging.InfoWithAttrs("Aggregator", "Refreshing capabilities due to workflow tool update",
			slog.String("type", event.Type))
		// Execute asynchronously to avoid blocking the event publisher and to ensure
		// the publisher has completed its operation before we query it for tools.
		// The goroutine scheduling provides the necessary separation without explicit delays.
		go a.UpdateCapabilities()
	}
}

// tryConnectWithToken attempts to establish a connection to an MCP server using an OAuth token.
// On success, it upgrades the session connection and returns a success result.
// On failure, it returns an error that the caller can use to determine next steps.
//
// This method delegates to the shared establishConnection helper to avoid code duplication.
// The issuer and scope parameters are used to create a MusterTokenStore that provides
// automatic token refresh via mcp-go's built-in OAuth handler.
func (a *AggregatorServer) tryConnectWithToken(ctx context.Context, serverName, serverURL, issuer, scope, accessToken string) (*mcp.CallToolResult, error) {
	result, err := establishConnection(ctx, a, serverName, serverURL, issuer, scope, accessToken)
	if err != nil {
		return nil, err
	}

	if result.Client != nil && a.connPool != nil {
		sessionID := getSessionIDFromContext(ctx)
		if sessionID != "" {
			a.connPool.Put(sessionID, serverName, result.Client)
		} else {
			logging.WarnWithAttrs("Aggregator", "Cannot pool client: no session ID in context",
				slog.String("server", serverName))
		}
	}

	// This connect runs from the OAuth browser callback, outside any MCP
	// request from the client. Without a push the new backend stays invisible
	// to sessions that already listed and cached their tools; the SSO connect
	// path (auth_resource.go) does the same.
	a.notifySubjectCapabilitiesChanged(api.GetSubjectFromContext(ctx), result)

	return result.FormatAsMCPResult(), nil
}

// ProtectedResourceMetadata contains OAuth information discovered from
// the /.well-known/oauth-protected-resource endpoint.
type ProtectedResourceMetadata struct {
	metadataURL        string
	resourceRequestURL string
	// AuthorizationServers lists the authorization server issuers advertised by the resource.
	AuthorizationServers []string
	// Issuer is the authorization server URL
	Issuer string
	// Scope is the space-separated list of required scopes
	Scope string
	// Resource is the canonical resource URI per RFC 9728 §3.2 (REQUIRED in
	// the spec but omitted by some real backends — log + accept on absence).
	// Used by RFC 8707 token-binding consumers downstream.
	Resource string
}

// overrideMetadataClients serve the RFC 8414 §3.3 verification fetch for the
// spec.auth.authorizationServer override: one client for each transport the
// namespaces get (egress.Clients), the process transport for muster's
// namespace and a guarded one for each distinct set of private hosts. One
// client each means one metadata cache, shared across backends and logins of
// namespaces with the same transport only: a document fetched from a host
// listed for one namespace never answers another.
var overrideMetadataClients = egress.NewClients(func(rt http.RoundTripper) *pkgoauth.Client {
	return pkgoauth.NewClient(pkgoauth.WithHTTPClient(metadataHTTPClient(rt)))
})

// metadataHTTPClient is the client of metadata fetches on rt.
func metadataHTTPClient(rt http.RoundTripper) *http.Client {
	client := egress.NewClient(rt)
	client.Timeout = pkgoauth.DefaultHTTPTimeout
	return client
}

// discoverProtectedResourceMetadata resolves the authorization server for an
// MCP server. When override is non-nil it skips PRM probing and uses the
// operator-pinned values, performing an RFC 8414 §3.3 self-verification fetch
// against the override issuer to fail closed on a wrong pin. Otherwise it
// follows the MCP OAuth specification for resource metadata discovery (RFC 9728).
//
// serverKey (api.MCPServerKey) chooses the transport (api.ServerTransport).
func discoverProtectedResourceMetadata(ctx context.Context, serverKey, serverURL string, override *api.MCPServerAuthAuthorizationServer) (*ProtectedResourceMetadata, error) {
	httpClient := egress.NewClient(api.ServerTransport(serverKey))
	httpClient.Timeout = 10 * time.Second
	namespace, _ := api.SplitMCPServerKey(serverKey)
	overrideMetadataClient := overrideMetadataClients.For(namespace)

	if override != nil {
		issuer := strings.TrimSuffix(override.Issuer, "/")
		if override.HasPinnedEndpoints() {
			// No discovery document to verify against: the operator pinned
			// the endpoints themselves (GitHub publishes none). The OAuth
			// handler holds them as pinned metadata, see
			// pinAuthorizationServer.
			logging.InfoWithAttrs("AuthTools", "oauth_authorization_server_pinned_endpoints_used",
				slog.String("issuer", issuer),
				slog.String("authorization_endpoint", override.AuthorizationEndpoint),
				slog.String("token_endpoint", override.TokenEndpoint))
		} else {
			// Fetching AS metadata at the pinned issuer also verifies it: the
			// discovery client applies the RFC 8414 §3.3 identity check, so a
			// typo or a stale pin fails closed here instead of driving an OAuth
			// flow against the wrong AS.
			if _, err := overrideMetadataClient.DiscoverMetadata(ctx, issuer); err != nil {
				return nil, fmt.Errorf("authorizationServer override (spec.auth.authorizationServer.issuer=%q): %w", issuer, err)
			}
			logging.InfoWithAttrs("AuthTools", "oauth_authorization_server_override_used",
				slog.String("issuer", issuer))
		}
		// The override opts out of RFC 9728 discovery, so the backend never
		// gets to declare its own resource identifier. The derived value is
		// the only one available, and filling it here keeps the caller from
		// probing for a resource this branch can never supply.
		resource, err := pkgoauth.DeriveResourceURI(serverURL)
		if err != nil {
			logging.Debug("AuthTools", "Cannot derive a resource indicator from %s: %v", serverURL, err)
		}
		return &ProtectedResourceMetadata{Issuer: issuer, Scope: override.Scopes, Resource: resource}, nil
	}

	// Step 1: WWW-Authenticate on 401.
	if md := tryWWWAuthenticate(ctx, httpClient, serverURL); md != nil {
		return md, nil
	}

	// Step 2 + 3: well-known paths (path-based first per MCP spec, then root).
	wellKnown, err := pkgoauth.ProtectedResourceMetadataURLs(serverURL)
	if err != nil {
		return nil, fmt.Errorf("parse server URL: %w", err)
	}

	var lastErr error
	for _, u := range wellKnown {
		md, err := fetchProtectedResourceMetadata(ctx, httpClient, u)
		if err == nil {
			err = validateDiscoveredResource(md, serverURL)
			if err == nil {
				return md, nil
			}
			logging.Warn("AuthTools", "Ignoring protected resource metadata at %s: %v", u, err)
		}
		lastErr = err
	}
	return nil, fmt.Errorf("RFC 9728 protected resource metadata not found at any well-known path (last attempt: %w); set spec.auth.authorizationServer.issuer to bypass discovery", lastErr)
}

// tryWWWAuthenticate makes an unauthenticated GET to the MCP URL and follows
// the WWW-Authenticate header's resource_metadata= URL when present, per
// MCP 2025-11-25 §"PRM Discovery Requirements". Returns nil (not an error)
// when the header is absent or carries no usable pointer — caller falls
// through to well-known probing. Each abandoned branch logs at debug so
// failures on this path remain diagnosable.
func tryWWWAuthenticate(ctx context.Context, httpClient *http.Client, serverURL string) *ProtectedResourceMetadata {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, serverURL, nil) //nolint:gosec // G704: the MCPServer's own URL, fetched through its egress-guarded client
	if err != nil {
		logging.Debug("AuthTools", "WWW-Authenticate probe: build request for %s failed: %v", serverURL, err)
		return nil
	}
	resp, err := httpClient.Do(req) //nolint:gosec // G704: egress-guarded client
	if err != nil {
		logging.Debug("AuthTools", "WWW-Authenticate probe: %s unreachable: %v", serverURL, err)
		return nil
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusUnauthorized {
		logging.Debug("AuthTools", "WWW-Authenticate probe: %s returned %d (need 401), falling through", serverURL, resp.StatusCode)
		return nil
	}
	// Header.Get returns the first value; RFC 7235 allows repeated header
	// instances, but ParseWWWAuthenticate already handles multiple challenges
	// inside one value, which is the form every real MCP backend emits.
	header := resp.Header.Get("WWW-Authenticate")
	if header == "" {
		logging.Debug("AuthTools", "WWW-Authenticate probe: %s 401 carried no WWW-Authenticate header", serverURL)
		return nil
	}
	challenge, err := pkgoauth.ParseWWWAuthenticate(header)
	if err != nil || challenge.ResourceMetadataURL == "" {
		logging.Debug("AuthTools", "WWW-Authenticate probe: %s carried no resource_metadata= pointer (parse err=%v)", serverURL, err)
		return nil
	}
	// The pointer comes from the backend's own header, so it is untrusted
	// input. A document on another origin can name any authorization server
	// and any resource identifier, which would bind the token to something
	// this backend does not own.
	if err := pkgoauth.ValidateAdvertisedMetadataURL(challenge.ResourceMetadataURL, serverURL); err != nil {
		logging.Warn("AuthTools", "WWW-Authenticate probe: ignoring the resource_metadata pointer of %s: %v", serverURL, err)
		return nil
	}
	md, err := fetchProtectedResourceMetadata(ctx, httpClient, challenge.ResourceMetadataURL)
	if err != nil {
		logging.Debug("AuthTools", "WWW-Authenticate probe: fetch %s failed: %v", challenge.ResourceMetadataURL, err)
		return nil
	}
	if err := validateDiscoveredResource(md, serverURL); err != nil {
		logging.Warn("AuthTools", "WWW-Authenticate probe: ignoring protected resource metadata for %s: %v", serverURL, err)
		return nil
	}
	md.resourceRequestURL = serverURL
	return md
}

// fetchProtectedResourceMetadata fetches and parses an RFC 9728 PRM document.
func fetchProtectedResourceMetadata(ctx context.Context, httpClient *http.Client, metadataURL string) (*ProtectedResourceMetadata, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, metadataURL, nil) //nolint:gosec // G704: RFC 9728 discovery through the MCPServer's egress-guarded client
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := httpClient.Do(req) //nolint:gosec // G704: egress-guarded client
	if err != nil {
		return nil, fmt.Errorf("failed to fetch resource metadata: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("resource metadata at %s returned status %d", metadataURL, resp.StatusCode)
	}

	var metadata struct {
		Resource             string   `json:"resource"`
		AuthorizationServers []string `json:"authorization_servers"`
		ScopesSupported      []string `json:"scopes_supported"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 1<<20)).Decode(&metadata); err != nil {
		return nil, fmt.Errorf("failed to parse resource metadata: %w", err)
	}
	if len(metadata.AuthorizationServers) == 0 {
		return nil, fmt.Errorf("no authorization servers in resource metadata at %s", metadataURL)
	}

	result := &ProtectedResourceMetadata{
		metadataURL:          metadataURL,
		Issuer:               metadata.AuthorizationServers[0],
		AuthorizationServers: metadata.AuthorizationServers,
		Resource:             metadata.Resource,
	}
	if len(metadata.ScopesSupported) > 0 {
		result.Scope = strings.Join(metadata.ScopesSupported, " ")
	}
	return result, nil
}

// stdioDefaultUser is a placeholder subject for non-OAuth transports, where no
// bearer token means there is no user identity to derive a subject from.
//
// Most tool calls don't need it at all: non-session-auth servers use a global
// client on ServerInfo.Client and never touch the session-keyed stores.
//
// It only matters when a non-OAuth muster instance has auth-required DOWNSTREAM
// servers (e.g. core_auth_login to an OAuth-protected MCP server). In production
// (OAuth-protected muster), the real subject from the bearer token is used instead.
//
// It is also injected as a session ID: the key of a request that carries no MCP
// transport session (MCP 2026-07-28, background work derived from a request).
// On earlier revisions over HTTP, getSessionIDFromContext prefers the
// per-connection transport session. See the SECURITY note there.
//
// Injected explicitly into context at the transport layer (SetContextFunc for
// stdio, middleware wrapper for unauthenticated HTTP). Never used as a silent
// fallback — getSessionIDFromContext returns "" if nothing was injected.
const stdioDefaultUser = "default-user"

// getUserSubjectFromContext extracts the authenticated user's subject (sub claim)
// from the request context. Returns "" if no subject is available.
//
// Resolution order:
//  1. api.SubjectContextKey (set by createAccessTokenInjectorMiddleware)
//  2. oauth.UserInfo.ID (set by mcp-oauth ValidateToken — survives middleware early-exit)
//  3. "" (no subject — caller must handle)
func getUserSubjectFromContext(ctx context.Context) string {
	if sub := api.GetSubjectFromContext(ctx); sub != "" {
		return sub
	}
	if userInfo, ok := oauthhandler.UserInfoFromContext(ctx); ok && userInfo != nil && userInfo.ID != "" {
		return userInfo.ID
	}
	return ""
}

// getTransportSessionID extracts the MCP transport session ID from the context.
// Returns "" if no MCP session is available.
func getTransportSessionID(ctx context.Context) string {
	if session := mcpserver.ClientSessionFromContext(ctx); session != nil {
		return session.SessionID()
	}
	return ""
}

// getSessionIDFromContext extracts the session ID (token family ID) from the
// request context. Returns "" if no session is available.
//
// Resolution order:
//  1. api.sessionIDContextKey (set by createAccessTokenInjectorMiddleware)
//  2. oauth.sessionIDKey (set by mcp-oauth ValidateToken — survives middleware early-exit)
//  3. the MCP transport session ID, when the only identity in context is the
//     stdioDefaultUser placeholder (i.e. muster itself is not OAuth-protected)
//  4. stdioDefaultUser, or "" when nothing was injected
//
// SECURITY: the session ID keys every piece of per-user state: OAuth tokens,
// the capability store behind session-scoped tool visibility (ADR 006) and the
// session connection pool. Only muster's inbound OAuth tells people apart: a
// server must verify every request and must not take a session or state
// handle for authentication (MCP 2026-07-28). A muster without inbound OAuth
// therefore serves one person. On MCP 2025-11-25 and earlier over HTTP its
// state is still kept per transport session (step 3), so two connections do
// not see each other's sign-ins, which ADR 006 section 4.1 asks for. MCP
// 2026-07-28 has no transport session: every request of such a muster is the
// one person (step 4), as on stdio, whose transport reports one constant
// session ID. warnUnauthenticatedListener warns when such a muster listens
// beyond loopback.
func getSessionIDFromContext(ctx context.Context) string {
	sessionID := api.GetSessionIDFromContext(ctx)
	if sessionID != "" && sessionID != stdioDefaultUser {
		return sessionID
	}
	if oauthSessionID, ok := oauthhandler.SessionIDFromContext(ctx); ok && oauthSessionID != "" {
		return oauthSessionID
	}
	if transportSessionID := getTransportSessionID(ctx); transportSessionID != "" {
		return transportSessionID
	}
	return sessionID
}

// tearDownSession clears all per-session server state: auth store entries,
// capability cache, pooled connections, and the subject tracker mapping.
// The oauth token store is NOT touched here — callers do that separately
// because the scope differs (per-user vs per-session).
func (a *AggregatorServer) tearDownSession(ctx context.Context, sessionID string) {
	if a.authStore != nil {
		if err := a.authStore.RevokeSession(ctx, sessionID); err != nil {
			logging.WarnWithAttrs("Aggregator", "Failed to revoke auth session",
				slog.String("sessionID", logging.TruncateIdentifier(sessionID)),
				slog.String("error", err.Error()))
		}
	}
	if a.capabilityStore != nil {
		if err := a.capabilityStore.Delete(ctx, sessionID); err != nil {
			logging.WarnWithAttrs("Aggregator", "Failed to delete session from capability store",
				slog.String("sessionID", logging.TruncateIdentifier(sessionID)),
				slog.String("error", err.Error()))
		}
	}
	a.sessionCatalogue.forget(sessionID)
	if a.connPool != nil {
		a.connPool.EvictSession(sessionID)
	}
	if a.subjectSessions != nil {
		a.subjectSessions.UntrackOAuth(sessionID)
	}
}

// tearDownSessionServer clears the per-(session, server) state: oauth token
// for the server's issuer, auth store entry, capability entry, and the
// pooled connection.
func (a *AggregatorServer) tearDownSessionServer(ctx context.Context, sessionID string, serverInfo *ServerInfo) {
	if authInfo := serverInfo.GetAuthInfo(); authInfo != nil && authInfo.Issuer != "" {
		if oauthHandler := api.GetOAuthHandler(); oauthHandler != nil && oauthHandler.IsEnabled() {
			oauthHandler.ClearTokenByIssuer(sessionID, api.ServerIssuerKey(serverInfo.Name, authInfo.Issuer))
		}
	}
	serverName := serverInfo.Name
	if a.authStore != nil {
		if err := a.authStore.Revoke(ctx, sessionID, serverName); err != nil {
			logging.WarnWithAttrs("Aggregator", "Failed to revoke auth",
				slog.String("sessionID", logging.TruncateIdentifier(sessionID)),
				slog.String("server", serverName),
				slog.String("error", err.Error()))
		}
	}
	if a.capabilityStore != nil {
		if err := a.capabilityStore.DeleteEntry(ctx, sessionID, serverName); err != nil {
			logging.WarnWithAttrs("Aggregator", "Failed to delete entry from capability store",
				slog.String("sessionID", logging.TruncateIdentifier(sessionID)),
				slog.String("server", serverName),
				slog.String("error", err.Error()))
		}
	}
	if a.connPool != nil {
		a.connPool.Evict(sessionID, serverName)
	}
}

// handleUserTokensDeletion handles DELETE /user-tokens for "sign out everywhere".
// It clears all downstream tokens for the authenticated user across all sessions
// and invalidates all capability cache entries. This endpoint requires a valid
// Bearer token (ValidateToken middleware).
//
// Responses:
//   - 204 No Content: All downstream tokens cleared
//   - 401 Unauthorized: Missing or invalid Bearer token / subject
func (a *AggregatorServer) handleUserTokensDeletion(w http.ResponseWriter, r *http.Request) {
	sub := api.GetSubjectFromContext(r.Context())
	if sub == "" {
		http.Error(w, "Unauthorized: missing subject", http.StatusUnauthorized)
		return
	}

	oauthHandler := api.GetOAuthHandler()
	if oauthHandler != nil && oauthHandler.IsEnabled() {
		oauthHandler.DeleteTokensByUser(sub)
	}

	if a.subjectSessions != nil {
		for _, sid := range a.subjectSessions.GetSessionIDs(sub) {
			a.tearDownSession(context.Background(), sid)
		}
	}

	logging.InfoWithAttrs("Aggregator", "All downstream tokens deleted for user via DELETE /user-tokens",
		slog.String("subject", logging.TruncateIdentifier(sub)))
	w.WriteHeader(http.StatusNoContent)
}

// handleAuthServerDeletion handles DELETE /auth/{server} for per-server disconnect.
// It clears the downstream token for a specific server, closes the MCP client connection,
// and invalidates the cache entry. This is the HTTP equivalent of the core_auth_logout tool.
//
// Responses:
//   - 204 No Content: Server disconnected and token cleared
//   - 401 Unauthorized: Missing or invalid Bearer token / subject
//   - 404 Not Found: Server not found in registry
func (a *AggregatorServer) handleAuthServerDeletion(w http.ResponseWriter, r *http.Request) {
	sub := api.GetSubjectFromContext(r.Context())
	if sub == "" {
		http.Error(w, "Unauthorized: missing subject", http.StatusUnauthorized)
		return
	}

	sessionID := getSessionIDFromContext(r.Context())
	if sessionID == "" {
		http.Error(w, "Unauthorized: missing session", http.StatusUnauthorized)
		return
	}

	serverName := r.PathValue("server")
	if serverName == "" {
		http.Error(w, "Bad Request: missing server name", http.StatusBadRequest)
		return
	}

	serverInfo, exists := a.registry.GetServerInfo(serverName)
	if !exists {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	a.tearDownSessionServer(context.Background(), sessionID, serverInfo)

	logging.InfoWithAttrs("Aggregator", "Server disconnected for session via DELETE /auth/{server}",
		slog.String("server", serverName),
		slog.String("sessionID", logging.TruncateIdentifier(sessionID)))
	w.WriteHeader(http.StatusNoContent)
}

// resolveUserTool attempts to resolve a tool name through the CapabilityStore.
// This is used for OAuth-protected servers where tools are cached per-session.
//
// Returns the server name and original tool name, or an error if not found.
// Callers create an on-demand client via getOrCreateClientForToolCall.
func (a *AggregatorServer) resolveUserTool(sessionID, exposedName string) (string, string, error) {
	if a.capabilityStore == nil {
		return "", "", fmt.Errorf("capability store not initialized")
	}

	// The entries are read before the capabilities: a server removed and
	// registered again while the store is read is then not the entry read
	// here, and its old capabilities record no route (ExposedToolNameOf).
	servers := a.registry.GetAllServers()

	// One read for the session's whole view, not one per server (#1225).
	caps, err := a.capabilityStore.GetAll(context.Background(), sessionID)
	if err != nil {
		return "", "", fmt.Errorf("capability store: %w", err)
	}

	for serverName, info := range servers {
		if !info.RequiresSessionAuth() {
			continue
		}
		c, ok := caps[serverName]
		if !ok || c == nil {
			continue
		}

		for _, tool := range c.Tools {
			// Compare without recording: only the match is recorded,
			// and only while the entry read above is still registered
			// (ExposedToolNameOf), so a removal in between leaves no
			// route to the removed server behind.
			if a.registry.PreviewExposedToolName(serverName, tool.Name) != exposedName {
				continue
			}
			if _, recorded := a.registry.ExposedToolNameOf(serverName, info, tool.Name); !recorded {
				break
			}
			return serverName, tool.Name, nil
		}
	}

	return "", "", fmt.Errorf("tool not found in capability store")
}

// exchangeTokenAndCreateClient performs a token exchange for the given server
// and returns an uninitialized MCP client together with the exchanged token's
// expiry time. The caller is responsible for initializing and pooling the
// client.
//
// This is the single implementation of the token exchange + client creation
// flow, used by both getOrCreateClientForToolCall (synchronous path) and
// backgroundTokenRefresh (async path).
func (a *AggregatorServer) exchangeTokenAndCreateClient(
	ctx context.Context,
	serverInfo *ServerInfo,
	sessionID string,
) (MCPClient, time.Time, string, error) {
	serverName := serverInfo.Name
	musterIssuer := a.getMusterIssuer()
	oauthHandler := api.GetOAuthHandler()
	if oauthHandler == nil || !oauthHandler.IsEnabled() {
		return nil, time.Time{}, "", fmt.Errorf("OAuth handler not available for token exchange to %s", serverName)
	}
	caller, delegated := api.DelegatedCallerFromContext(ctx)
	if delegated && serverInfo.AuthConfig.TokenExchange.IDJAG != nil {
		return nil, time.Time{}, "", fmt.Errorf("ID-JAG delegation requires Dex delegation support")
	}
	var idToken, userID string
	if delegated {
		idToken, userID = caller.Token, delegatedCacheKey(sessionID, serverName)
	} else {
		if serverInfo.AuthConfig.TokenExchange.IDJAG != nil {
			idToken = getIDTokenForIDJAG(ctx, sessionID, musterIssuer, a.sessionRefresher())
		} else {
			idToken = getIDTokenForForwarding(ctx, sessionID, musterIssuer, a.sessionRefresher())
		}
		if idToken == "" {
			return nil, time.Time{}, "", fmt.Errorf("no ID token available for token exchange to %s", serverName)
		}
		if expired, err := pkgoauth.IsExpired(idToken); expired {
			return nil, time.Time{}, "", expiredTokenError("ID token", serverName, err)
		}
		var err error
		userID, err = pkgoauth.Subject(idToken)
		if err != nil || userID == "" {
			return nil, time.Time{}, "", fmt.Errorf("failed to extract user ID from token for %s: %w", serverName, err)
		}
	}

	var clientID, clientSecret string
	if serverInfo.AuthConfig.TokenExchange.ClientCredentialsSecretRef != nil {
		credentials, err := loadTokenExchangeCredentials(ctx, serverInfo)
		if err != nil {
			api.ReportMCPServerTokenExchange(serverName, err)
			return nil, time.Time{}, "", fmt.Errorf("failed to load client credentials for %s: %w", serverName, err)
		}
		clientID, clientSecret = credentials.ClientID, credentials.ClientSecret
	}

	// Stamp the runtime state onto a value copy; never mutate
	// serverInfo.AuthConfig.TokenExchange in place, it is shared with the registry
	// definition (see api.TokenExchangeConfig.WithResolvedRuntime).
	exchangeConfig, err := serverInfo.AuthConfig.TokenExchange.WithResolvedRuntime(
		clientID,
		clientSecret,
		serverInfo.AuthConfig.RequiredAudiences,
	)
	exchangeConfig.ServerName = serverName
	if err != nil {
		logging.WarnWithAttrs("Aggregator", "Failed to format audience scopes (continuing without audiences)",
			slog.String("server", serverName),
			slog.String("error", err.Error()))
	}
	if delegated {
		if exchangeConfig, err = a.withDelegation(caller, serverInfo, exchangeConfig); err != nil {
			logDelegatedExchange(caller, sessionID, serverName, err)
			return nil, time.Time{}, "", err
		}
	}

	backendToken, err := exchangeBackendToken(
		ctx, serverInfo, oauthHandler, idToken, userID, &exchangeConfig.TokenExchangeConfig,
	)
	if delegated {
		logDelegatedExchange(caller, sessionID, serverName, err)
	}
	// The server's state follows a failure that is the server's (credentials,
	// endpoint, connector) and recovers on a success; a caller's own failure
	// stays this caller's.
	api.ReportMCPServerTokenExchange(serverName, err)
	if err != nil {
		return nil, time.Time{}, "", fmt.Errorf("token exchange failed for %s: %w", serverName, err)
	}
	exchangedToken, tokenExpiry := backendToken.AccessToken, backendToken.ExpiresAt

	reexchange, onStaleToken := a.makeTokenExchangeRefreshClosures(
		serverName, sessionID, userID, musterIssuer, oauthHandler, &exchangeConfig,
	)
	headerFunc := makeTokenExchangeHeaderFunc(serverName, exchangedToken, tokenExpiry, reexchange, onStaleToken)

	headers, err := sessionHeaders(ctx, serverInfo)
	if err != nil {
		return nil, time.Time{}, "", err
	}
	client := internalmcp.NewStreamableHTTPClientWithHeaderFunc(serverInfo.URL, headerFunc).WithHeaders(headers).WithMeta(serverInfo.RequestMeta).WithTimeout(serverInfo.Timeout).WithMaxCallDuration(serverInfo.MaxCallDuration).WithTransport(a.backendTransport(serverInfo.Name))
	if exchangeConfig.IDJAG != nil {
		tokenExpiry = time.Time{}
	}
	return client, tokenExpiry, exchangedToken, nil
}

// getOrCreateClientForToolCall returns a pooled or freshly created MCP client
// for tool execution against an OAuth-protected server.
//
// The lookup order is:
//  1. Connection pool hit -> return pooled client with no-op cleanup
//  2. Pool miss -> create client, initialize, pool it, return with no-op cleanup
//
// The auth method is determined from ServerInfo.AuthConfig:
//   - Token exchange (RFC 8693): exchanges a fresh ID token for a server-specific token
//   - Token forwarding: forwards the user's ID token directly
//   - Standard OAuth (DynamicAuthClient): uses the token store via session ID
func (a *AggregatorServer) getOrCreateClientForToolCall(
	ctx context.Context,
	serverName string,
	sessionID string,
	sub string,
) (MCPClient, func(), error) {
	serverInfo, exists := a.registry.GetServerInfo(serverName)
	if !exists {
		return nil, nil, fmt.Errorf("server %s not found in registry", serverName)
	}
	// No connection, no forwarded and no exchanged token for a server the
	// caller may not see.
	if view := api.CallerVisibility(ctx); !view.Sees(serverName) {
		return nil, nil, unseenError(view, fmt.Sprintf("server %s not found in registry", serverName))
	}

	if ShouldUsePrincipalToken(serverInfo) {
		// muster obtains the principal's credential itself: there is no
		// sign-in to require, only a caller that is the principal, or a
		// person who holds a grant of the server's provider App.
		if err := principalServerAccessRefusal(ctx, serverInfo); err != nil {
			return nil, nil, err
		}
		if reachedWithGrant(ctx, serverInfo) {
			if err := a.requireAppGrant(ctx, serverInfo, sessionID, sub); err != nil {
				return nil, nil, err
			}
		}
	} else if err := a.requireSessionAuth(ctx, serverInfo, sessionID, sub); err != nil {
		return nil, nil, err
	}

	// Check the connection pool first.
	if a.connPool != nil {
		if pooledClient, ok := a.connPool.Get(sessionID, serverName); ok {
			if !ShouldUseTokenExchange(serverInfo) {
				logging.DebugWithAttrs("Aggregator", "Pool hit",
					slog.String("sessionID", logging.TruncateIdentifier(sessionID)),
					slog.String("server", serverName))
				return pooledClient, func() {}, nil
			}

			tokenExpired := a.connPool.IsTokenExpired(sessionID, serverName)
			tokenExpiringSoon := a.connPool.IsTokenExpiringSoon(sessionID, serverName, tokenExchangeRefreshMargin)

			switch {
			case tokenExpired:
				// Token is dead -- must renew synchronously.
				logging.InfoWithAttrs("Aggregator", "Token expired, synchronous re-exchange required",
					slog.String("server", serverName),
					slog.String("sessionID", logging.TruncateIdentifier(sessionID)))
				a.connPool.Evict(sessionID, serverName)
				// Fall through to pool-miss path.

			case tokenExpiringSoon:
				// Token still valid but nearing expiry -- return it immediately
				// and refresh in the background via singleflight.
				logging.InfoWithAttrs("Aggregator", "Token expiring soon, triggering background refresh",
					slog.String("server", serverName),
					slog.String("sessionID", logging.TruncateIdentifier(sessionID)))
				a.triggerBackgroundTokenRefresh(sessionID, serverName)
				return pooledClient, func() {}, nil

			default:
				// Token is healthy.
				logging.DebugWithAttrs("Aggregator", "Pool hit",
					slog.String("sessionID", logging.TruncateIdentifier(sessionID)),
					slog.String("server", serverName))
				return pooledClient, func() {}, nil
			}
		}
	}

	sc, err := a.newSessionClient(ctx, serverInfo, sessionID, sub, false)
	if err != nil {
		return nil, nil, err
	}
	client, tokenExpiry, exchangedToken := sc.client, sc.tokenExpiry, sc.exchangedToken

	// Pool the client for future reuse. For token-exchange clients,
	// record the token expiry to enable proactive refresh.
	if a.connPool != nil {
		a.connPool.PutWithExpiry(sessionID, serverName, client, tokenExpiry)
		if exchangedToken != "" {
			a.connPool.SetExchangedToken(sessionID, serverName, exchangedToken)
		}
		logging.DebugWithAttrs("Aggregator", "Pooled new client",
			slog.String("sessionID", logging.TruncateIdentifier(sessionID)),
			slog.String("server", serverName))
	}
	// The session's cached entry came from an earlier connection; the
	// backend behind this one may be another process.
	a.relistOnConnect(ctx, serverName, sessionID, client)

	return client, func() {}, nil
}

// callToolWithTokenExchangeRetry calls a tool on a session-scoped client and
// answers for the session's authentication when the call cannot be made.
//
// A session that is not authenticated to the server, and a session whose
// credential the backend refuses with a 401 during the call, both get the
// auth_required answer (authRequiredAnswer): the server's sign-in link, never
// the backend's 401 as a transport error. The refused credential is retired
// first -- the authenticated mark revoked, the pooled client closed, the
// service state synced when this was the server's last live connection -- so
// auth://status, list_tools and core_auth_login agree with the answer (#1276).
//
// A token-exchange server gets one retry before that: its token has a fixed
// lifetime baked into the client's headerFunc, so a 401 from a pooled client
// usually means the token expired while pooled. The stale entry is evicted,
// a fresh client re-exchanges the token, and the call is made again; only a
// refusal of the fresh token is an authentication loss.
//
// A forwarded token issued moments ago is not a refused credential either
// (refusedFreshForward): the backend likely does not know the issuer's new
// signing key yet. The session keeps its authentication and connection, and
// the call is answered with a transient error to retry shortly.
func (a *AggregatorServer) callToolWithTokenExchangeRetry(
	ctx context.Context,
	serverName string,
	originalToolName string,
	args map[string]any,
	sessionID string,
	sub string,
) (*mcp.CallToolResult, error) {
	client, cleanup, err := a.getOrCreateClientForToolCall(ctx, serverName, sessionID, sub)
	if err != nil {
		if notAuthenticated, ok := errors.AsType[*sessionNotAuthenticatedError](err); ok {
			return a.authRequiredAnswer(ctx, serverName, originalToolName, args, sessionID, sub, notAuthenticated.reason())
		}
		if a.connectRefusedSignIn(serverName, err) {
			// No pooled connection, and the server refused the session's
			// stored grant on the handshake: the same loss as a 401 during
			// the call. The login the answer starts drops the refused grant
			// before it issues the server's sign-in link.
			a.makeSessionAuthLossHandler(sessionID, serverName)(err.Error())
			return a.authRequiredAnswer(ctx, serverName, originalToolName, args, sessionID, sub, "the server rejected this session's credentials")
		}
		return nil, fmt.Errorf("failed to connect to server %s: %w", serverName, err)
	}
	defer cleanup()

	result, callErr := client.CallTool(ctx, originalToolName, args)
	if callErr == nil {
		return a.answerGrantRequired(ctx, serverName, sessionID, sub, result), nil
	}
	if invalidParams(callErr) {
		return nil, a.refusedSessionArguments(ctx, serverName, sessionID, originalToolName, client, callErr)
	}

	serverInfo, exists := a.registry.GetServerInfo(serverName)
	if !exists || !credentialRefused(callErr) {
		return nil, callErr
	}

	if ShouldUsePrincipalToken(serverInfo) && reachedWithGrant(ctx, serverInfo) {
		// The person's grant of the App serves every server that receives
		// it: one server refusing it drops this session's connection only.
		// The next call opens a new one with the grant muster then holds.
		a.disconnectSessionServer(ctx, sessionID, serverName)
		return nil, fmt.Errorf("server %s refused your grant of provider App %s: %w. "+
			"If the provider no longer accepts the grant, run core_auth_logout app=%s, then core_auth_login app=%s",
			serverName, grantAppOf(serverInfo), callErr, grantAppOf(serverInfo), grantAppOf(serverInfo))
	}
	if ShouldUsePrincipalToken(serverInfo) {
		// The principal has no sign-in to be sent to. The next call opens a
		// new connection, with a token TokenFor holds or obtains.
		if a.connPool != nil {
			a.connPool.Evict(sessionID, serverName)
		}
		return nil, fmt.Errorf("server %s refused the organization principal's token: %w", serverName, callErr)
	}

	if refusedFreshForward(client, callErr) {
		logging.WarnWithAttrs("Aggregator", "Fresh token refused: the backend may not know the issuer's new signing key yet; the session keeps its connection",
			slog.String("server", serverName),
			slog.String("sessionID", logging.TruncateIdentifier(sessionID)),
			slog.String("error", callErr.Error()))
		return freshTokenRefusedAnswer(serverName), nil
	}

	if ShouldUseTokenExchange(serverInfo) {
		logging.InfoWithAttrs("Aggregator", "Token expired for token-exchange server, evicting pooled client and re-exchanging",
			slog.String("server", serverName),
			slog.String("sessionID", logging.TruncateIdentifier(sessionID)))

		if a.connPool != nil {
			a.connPool.Evict(sessionID, serverName)
		}

		retryClient, retryCleanup, retryErr := a.getOrCreateClientForToolCall(api.WithTokenExchangeRefresh(ctx), serverName, sessionID, sub)
		if retryErr != nil {
			return nil, fmt.Errorf("retry after token re-exchange failed for %s: %w", serverName, retryErr)
		}
		defer retryCleanup()

		result, callErr = retryClient.CallTool(ctx, originalToolName, args)
		if callErr == nil || !credentialRefused(callErr) {
			return result, callErr
		}
	}

	// The backend refused the credential this session's connection presents.
	// The connection is dead for the session whatever the backend's reason --
	// a grant revoked at the authorization server, a server that switched to
	// another authorization server underneath a session connected before --
	// and the session is back to auth_required for the server.
	a.makeSessionAuthLossHandler(sessionID, serverName)(callErr.Error())
	return a.authRequiredAnswer(ctx, serverName, originalToolName, args, sessionID, sub, "the server rejected this session's credentials")
}

// triggerBackgroundTokenRefresh launches a background goroutine to re-exchange
// the token for a token-exchange server and replace the pooled client.
// Concurrent calls for the same (sessionID, serverName) are deduplicated via
// singleflight -- only the first caller spawns the goroutine.
func (a *AggregatorServer) triggerBackgroundTokenRefresh(sessionID, serverName string) {
	sfKey := sessionID + "/" + serverName
	go func() {
		_, _, _ = a.tokenRefreshGroup.Do(sfKey, func() (any, error) {
			a.backgroundTokenRefresh(sessionID, serverName)
			return nil, nil
		})
	}()
}

// backgroundTokenRefresh performs a token re-exchange and replaces the pooled
// client with a freshly authenticated one. The old client is closed after a
// delay (deferredCloseDelay) to let any in-flight requests complete.
//
// Failures are logged but never propagated -- the caller already received the
// still-valid pooled client, and callToolWithTokenExchangeRetry handles the
// case where the token expires before the background refresh succeeds.
func (a *AggregatorServer) backgroundTokenRefresh(sessionID, serverName string) {
	ctx := context.Background()

	serverInfo, exists := a.registry.GetServerInfo(serverName)
	if !exists || !ShouldUseTokenExchange(serverInfo) {
		return
	}

	client, tokenExpiry, exchangedToken, err := a.exchangeTokenAndCreateClient(ctx, serverInfo, sessionID)
	if err != nil {
		logging.WarnWithAttrs("Aggregator", "Background token refresh failed",
			slog.String("server", serverName),
			slog.String("sessionID", logging.TruncateIdentifier(sessionID)),
			slog.String("error", err.Error()))
		return
	}

	a.recordHandshakes(serverName, client)
	if err := client.Initialize(ctx); err != nil {
		_ = client.Close()
		logging.WarnWithAttrs("Aggregator", "Background refresh: client init failed",
			slog.String("server", serverName),
			slog.String("sessionID", logging.TruncateIdentifier(sessionID)),
			slog.String("error", err.Error()))
		return
	}

	if a.connPool != nil {
		a.connPool.PutWithDeferredClose(sessionID, serverName, client, tokenExpiry, deferredCloseDelay)
		if exchangedToken != "" {
			a.connPool.SetExchangedToken(sessionID, serverName, exchangedToken)
		}
	}

	logging.InfoWithAttrs("Aggregator", "Background token refresh completed",
		slog.String("server", serverName),
		slog.String("sessionID", logging.TruncateIdentifier(sessionID)))
}

// ============================================================================
// MetaToolsDataProvider interface implementation
// ============================================================================
// The following methods implement the api.MetaToolsDataProvider interface,
// enabling the metatools package to access tools, resources, and prompts
// through the aggregator.

// ListToolsForContext returns all available tools for the current user context.
// This is used by the metatools package to provide user-scoped tool visibility.
//
// The method extracts the session ID from the context and returns tools
// appropriate for that session's authentication state. This includes:
//   - MCP server tools (prefixed with x_<server>_)
//   - Core muster tools (prefixed with core_) from internal providers
//
// The core tools are collected from workflow, service, config, mcpserver,
// events, and auth providers.
func (a *AggregatorServer) ListToolsForContext(ctx context.Context) []mcp.Tool {
	sessionID := getSessionIDFromContext(ctx)
	if sessionID == "" {
		logging.Warn("Aggregator", "ListToolsForContext: no session ID in context — returning core tools only")
		coreTools, _ := a.coreTools()
		return a.applyApprovals(ctx, coreTools)
	}
	start := time.Now()
	wait := a.startReadyWait()
	principal, isPrincipal := api.OrganizationPrincipalFromContext(ctx)
	snapshot := api.UsesCatalogueSnapshot(ctx)

	// A listing shows what the session's start connects, so it waits for the
	// fan-out when one is still running; a person's subject-scoped grants make
	// their servers' tools visible to every session of that person, not only
	// to the one that logged in. Both waits end with the Server ready wait.
	var allTools []mcp.Tool
	var cached bool
	if !snapshot {
		a.awaitSessionBootstrap(ctx, sessionID, wait)
		if isPrincipal {
			// A principal's servers connect with its own token.
			a.connectPrincipalServers(ctx, principal)
		} else {
			a.adoptSubjectGrantsWithin(ctx, sessionID, getUserSubjectFromContext(ctx), wait)
		}
		allTools, cached = a.cachedSessionTools(ctx, sessionID, wait)
	}

	if !cached {
		mcpServerTools := a.GetToolsForSession(ctx, sessionID, wait)
		coreTools, workflowSteps := a.coreTools()
		allTools = make([]mcp.Tool, 0, len(mcpServerTools)+len(coreTools))
		allTools = append(allTools, mcpServerTools...)
		allTools = append(allTools, coreTools...)
		deriveWorkflowReadOnlyHints(allTools, workflowSteps)
	}
	if isPrincipal {
		allTools = a.principalTools(principal, allTools)
	}
	// The approval settings come last: a blocked tool leaves the catalogue,
	// after a workflow's read-only hint was derived from the tools its steps
	// call (a workflow with a blocked step is refused at that step).
	allTools = a.applyApprovals(ctx, allTools)

	logging.DebugWithAttrs("Aggregator", "ListToolsForContext: returning tools",
		slog.Int("total", len(allTools)),
		slog.Bool("cached", cached),
		slog.Float64("duration_s", time.Since(start).Seconds()),
		slog.String("sessionID", logging.TruncateIdentifier(sessionID)))

	return allTools
}

// ListResourcesForContext returns all available resources for the current session context.
func (a *AggregatorServer) ListResourcesForContext(ctx context.Context) []api.ResourceOrigin {
	sessionID := getSessionIDFromContext(ctx)
	if sessionID == "" {
		logging.Warn("Aggregator", "ListResourcesForContext: no session ID in context — returning empty")
		return nil
	}
	wait := a.startReadyWait()
	a.awaitSessionBootstrap(ctx, sessionID, wait)
	a.adoptSubjectGrantsWithin(ctx, sessionID, getUserSubjectFromContext(ctx), wait)
	return a.GetResourcesForSession(ctx, sessionID, wait)
}

// ListPromptsForContext returns all available prompts for the current session context.
func (a *AggregatorServer) ListPromptsForContext(ctx context.Context) []api.PromptOrigin {
	sessionID := getSessionIDFromContext(ctx)
	if sessionID == "" {
		logging.Warn("Aggregator", "ListPromptsForContext: no session ID in context — returning empty")
		return nil
	}
	wait := a.startReadyWait()
	a.awaitSessionBootstrap(ctx, sessionID, wait)
	a.adoptSubjectGrantsWithin(ctx, sessionID, getUserSubjectFromContext(ctx), wait)
	return a.GetPromptsForSession(ctx, sessionID, wait)
}

// ReadResource retrieves the contents of a resource by URI.
// This resolves the resource URI to its origin server and reads the content.
//
// serverName selects the backend when several servers expose the same URI --
// resource URIs carrying a scheme are not prefixed, so collisions are possible.
// Pass an empty string when the URI is unambiguous; an ambiguous URI without a
// selector is an error rather than an arbitrary pick.
//
// A per-user server's resource is read through the calling session's own
// connection, as a tool call of the session is made (clientForRead).
func (a *AggregatorServer) ReadResource(ctx context.Context, uri, serverName string) (*mcp.ReadResourceResult, error) {
	view := api.CallerVisibility(ctx)
	sees := seesFunc(view)
	// Resolve the exposed URI back to server and original URI
	resolve := func() (string, string, error) {
		if serverName != "" {
			originalURI, err := a.registry.ResolveResourceNameForServer(uri, serverName, sees)
			return serverName, originalURI, err
		}
		return a.registry.ResolveResourceNameOf(uri, sees)
	}
	resolvedServer, originalURI, err := resolve()
	if sessionID := getSessionIDFromContext(ctx); err != nil && sessionID != "" {
		// A per-user server's URIs are known once a listing of the session's
		// view recorded them: a session that never listed resources -- or
		// one that listed before a muster restart -- assembles its view now.
		a.ListResourcesForContext(ctx)
		resolvedServer, originalURI, err = resolve()
		if err != nil && serverName == "" {
			// A URI no listing names, one a resource template fills such as
			// a person's mailbox, is read where it is subscribed to: from a
			// per-user server only, as the session, never with muster's
			// own identity.
			resolvedServer, originalURI, err = a.resolveSubscribedResource(ctx, sessionID, uri)
			if info, ok := a.registry.GetServerInfo(resolvedServer); err == nil && (!ok || !info.RequiresSessionAuth()) {
				err = fmt.Errorf("unknown resource %s", uri)
			}
		}
	}
	if err != nil {
		return nil, fmt.Errorf("failed to resolve resource URI: %w", err)
	}
	serverName = resolvedServer
	if !view.Sees(serverName) {
		return nil, unseenError(view, "failed to resolve resource URI: resource not found: "+uri)
	}

	client, err := a.clientForRead(ctx, serverName)
	if err != nil {
		return nil, fmt.Errorf("server not available: %w", err)
	}

	// Read the resource from the backend server
	result, err := client.ReadResource(ctx, originalURI)
	if err != nil {
		return nil, fmt.Errorf("resource read failed: %w", err)
	}

	return result, nil
}

// GetPrompt executes a prompt with the provided arguments.
// This resolves the prompt name to its origin server and retrieves the prompt.
func (a *AggregatorServer) GetPrompt(ctx context.Context, name string, args map[string]string) (*mcp.GetPromptResult, error) {
	// Resolve the exposed name back to server and original prompt name
	serverName, originalName, err := a.registry.ResolvePromptName(name)
	if err != nil && getSessionIDFromContext(ctx) != "" {
		// As in ReadResource: the session's view records a per-user
		// server's prompt names.
		a.ListPromptsForContext(ctx)
		serverName, originalName, err = a.registry.ResolvePromptName(name)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to resolve prompt name: %w", err)
	}
	if view := api.CallerVisibility(ctx); !view.Sees(serverName) {
		return nil, unseenError(view, "failed to resolve prompt name: prompt not found: "+name)
	}

	client, err := a.clientForRead(ctx, serverName)
	if err != nil {
		return nil, fmt.Errorf("server not available: %w", err)
	}

	// Convert string args to interface{} args for the client
	clientArgs := make(map[string]any)
	for k, v := range args {
		clientArgs[k] = v
	}

	// Get the prompt from the backend server
	result, err := client.GetPrompt(ctx, originalName, clientArgs)
	if err != nil {
		return nil, fmt.Errorf("prompt retrieval failed: %w", err)
	}

	return result, nil
}

// clientForRead returns the client a resource read or a prompt retrieval of
// serverName goes through: a shared server's client, or a per-user server's
// connection of the calling session, pooled or opened as a tool call opens it
// (getOrCreateClientForToolCall). A session not signed in to the per-user
// server gets its sign-in-required error.
func (a *AggregatorServer) clientForRead(ctx context.Context, serverName string) (MCPClient, error) {
	info, ok := a.registry.GetServerInfo(serverName)
	if !ok || !info.RequiresSessionAuth() {
		return a.registry.GetClient(serverName)
	}
	sessionID := getSessionIDFromContext(ctx)
	if sessionID == "" {
		return nil, fmt.Errorf("server %s requires authentication but no session is available", serverName)
	}
	client, cleanup, err := a.getOrCreateClientForToolCall(ctx, serverName, sessionID, getUserSubjectFromContext(ctx))
	if err != nil {
		return nil, err
	}
	cleanup()
	return client, nil
}

// needsManualLogin reports whether a person connects the server with
// core_auth_login: it requires per-session authentication and is not
// SSO-enabled. SSO servers (token forwarding/exchange) are authenticated by
// the admin's configuration, not the user -- a manual login cannot fix an
// SSO failure.
func needsManualLogin(info *ServerInfo) bool {
	return info.RequiresSessionAuth() && !ShouldUseTokenExchange(info) && !ShouldUseTokenForwarding(info) && !ShouldUsePrincipalToken(info)
}

// ListServersRequiringAuth returns a list of servers that require authentication
// for the current session. This enables the list_tools meta-tool to inform users
// about servers that are available but require authentication before their tools
// become visible.
//
// The method checks each registered server and returns those that:
//   - Require per-session authentication (RequiresSessionAuth)
//   - The session has not yet authenticated to
//   - Are NOT SSO-configured (token forwarding/exchange), nor for an
//     organization's principal, unless the person reaches such a server with
//     a grant of its provider App they do not hold (App names the App)
//   - Are up: a server whose service is down (deactivated, stopped, failed)
//     cannot be unlocked by a sign-in, and core_auth_login refuses a
//     deactivated one (#1211)
//
// This is part of the server-side meta-tools migration (Issue #343) to provide
// better visibility into which servers need authentication.
func (a *AggregatorServer) ListServersRequiringAuth(ctx context.Context) []api.ServerAuthInfo {
	if _, ok := api.OrganizationPrincipalFromContext(ctx); ok {
		// A sign-in needs a person: none would unlock anything for the
		// principal.
		return nil
	}
	sessionID := getSessionIDFromContext(ctx)
	servers := a.registry.GetAllServers()
	view := api.CallerVisibility(ctx)
	snapshot := api.UsesCatalogueSnapshot(ctx)
	var cached selectorView
	if snapshot {
		cached = a.selectorSessionView(ctx, sessionID)
	}

	var authRequired []api.ServerAuthInfo
	// Evaluated only for a server awaiting a sign-in: the check logs every
	// refusal.
	signInRefusal := sync.OnceValue(func() error { return api.SignInCheckRefusal(ctx) })

	for name, info := range servers {
		if info.IsDown() || !view.Sees(name) {
			continue
		}
		var appGrant, connecting bool
		if snapshot {
			appGrant = reachedWithGrant(ctx, info) && principalServerAccessRefusal(ctx, info) == nil
			_, connecting = slices.BinarySearch(cached.connecting, name)
		} else {
			appGrant = a.awaitsAppGrantFor(ctx, info, sessionID)
			connecting = a.config.ServerReadyWait > 0 && a.serverConnecting(sessionID, name)
		}
		// Ordinary discovery names the server as connecting. Selector
		// resolution still counts it while the tools are being fetched.
		candidate := needsManualLogin(info) || appGrant || snapshot && connecting
		if !candidate || connecting && !snapshot {
			continue
		}

		if snapshot {
			if cached.caps[name] != nil {
				continue
			}
		} else if a.authStore != nil {
			authenticated, _ := a.authStore.IsAuthenticated(ctx, sessionID, name)
			if authenticated {
				continue
			}
		}

		entry := api.ServerAuthInfo{
			Name:       name,
			Status:     "auth_required",
			AuthTool:   "core_auth_login",
			ToolPrefix: a.registry.ExposedToolPrefix(name),
			Family:     a.registry.GroupedFamily(name),
		}
		if appGrant {
			entry.App = grantAppOf(info)
		}
		// core_auth_login refuses a sign-in the check cannot pass, so it is
		// not advertised for one.
		if refusal := signInRefusal(); refusal != nil {
			entry.AuthTool = ""
			entry.Error = signInCheckRefusedMessage(name, refusal)
		}
		authRequired = append(authRequired, entry)
	}

	logging.DebugWithAttrs("Aggregator", "ListServersRequiringAuth",
		slog.Int("servers", len(authRequired)),
		slog.String("sessionID", logging.TruncateIdentifier(sessionID)))

	return authRequired
}
