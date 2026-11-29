package testing

import (
	"context"
	"crypto/ecdsa"
	"os"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
)

// TestCategory represents the category of tests to execute
type TestCategory string

const (
	// CategoryBehavioral represents BDD-style behavioral tests
	CategoryBehavioral TestCategory = "behavioral"
	// CategoryIntegration represents integration and end-to-end tests
	CategoryIntegration TestCategory = "integration"
)

// TestConcept represents the core muster concept being tested
type TestConcept string

const (
	// ConceptWorkflow represents Workflow execution tests
	ConceptWorkflow TestConcept = "workflow"
	// ConceptMCPServer represents MCPServer management tests
	ConceptMCPServer TestConcept = "mcpserver"

	// ConceptService represents Service lifecycle tests
	ConceptService TestConcept = "service"
)

// TestResult represents the result of test execution
type TestResult string

const (
	// ResultPassed indicates the test passed successfully
	ResultPassed TestResult = "PASSED"
	// ResultFailed indicates the test failed
	ResultFailed TestResult = "FAILED"
	// ResultSkipped indicates the test was skipped
	ResultSkipped TestResult = "SKIPPED"
	// ResultError indicates an error occurred during test execution
	ResultError TestResult = "ERROR"
	// ResultPending indicates a scenario marked pending: the specification
	// of a feature that does not exist yet. It is not run unless asked for,
	// and when it runs and fails it stays pending.
	ResultPending TestResult = "PENDING"
)

// ExecutionMode represents the mode of test execution
type ExecutionMode string

const (
	// ExecutionModeCLI represents command line interface execution
	ExecutionModeCLI ExecutionMode = "cli"
	// ExecutionModeMCPServer represents MCP server execution via stdio
	ExecutionModeMCPServer ExecutionMode = "mcp-server"
)

// TestLogger provides centralized logging for test execution
type TestLogger interface {
	// Debug logs debug-level messages (only shown when debug=true)
	Debug(format string, args ...interface{})
	// Info logs info-level messages (shown when verbose=true or debug=true)
	Info(format string, args ...interface{})
	// Error logs error-level messages (always shown)
	Error(format string, args ...interface{})
	// IsDebugEnabled returns whether debug logging is enabled
	IsDebugEnabled() bool
	// IsVerboseEnabled returns whether verbose logging is enabled
	IsVerboseEnabled() bool
}

// TestConfiguration defines the overall test execution configuration
type TestConfiguration struct {
	// Timeout is the overall test execution timeout
	Timeout time.Duration `yaml:"timeout"`
	// Category filter for test execution
	Category TestCategory `yaml:"category,omitempty"`
	// Concept filter for test execution
	Concept TestConcept `yaml:"concept,omitempty"`
	// Scenario filter for specific scenario execution
	Scenario string `yaml:"scenario,omitempty"`
	// Mode filter: run only the scenarios whose pre_configuration.mode is
	// this ("filesystem" or "kubernetes"); empty runs both.
	Mode string `yaml:"mode,omitempty"`
	// PostgresOnly runs only the scenarios with pre_configuration.postgres.
	PostgresOnly bool `yaml:"postgres_only,omitempty"`
	// Parallel is the number of parallel test workers
	Parallel int `yaml:"parallel"`
	// StartupParallel bounds how many scenarios may be in their
	// instance-startup phase concurrently. 0 selects the default; negative
	// disables the bound. See defaultStartupParallel.
	StartupParallel int `yaml:"startup_parallel,omitempty"`
	// FailFast stops execution on first failure
	FailFast bool `yaml:"fail_fast"`
	// Verbose enables detailed output
	Verbose bool `yaml:"verbose"`
	// Debug enables debug logging and MCP tracing
	Debug bool `yaml:"debug"`
	// ConfigPath is the path to test scenario definitions
	ConfigPath string `yaml:"config_path,omitempty"`
	// ReportPath is the path to save detailed test reports
	ReportPath string `yaml:"report_path,omitempty"`
	// BasePort is the starting port number for muster instances
	BasePort int `yaml:"base_port,omitempty"`
	// KeepTempConfig keeps temporary config directory after test execution
	KeepTempConfig bool `yaml:"keep_temp_config,omitempty"`
	// ServeBinary is the muster binary the run's instances serve with, set
	// by the runner before the run header is reported.
	ServeBinary *ServeBinary `yaml:"serve_binary,omitempty"`
	// IncludePending runs the scenarios marked pending too. A pending
	// scenario named by Scenario runs without it.
	IncludePending bool `yaml:"include_pending,omitempty"`
}

// TestScenario defines a single test scenario
type TestScenario struct {
	// Name is the unique identifier for the scenario
	Name string `yaml:"name"`
	// Category is the test category (behavioral, integration)
	Category TestCategory `yaml:"category"`
	// Concept is the core concept being tested
	Concept TestConcept `yaml:"concept"`
	// Description provides human-readable scenario description
	Description string `yaml:"description"`
	// Prerequisites define setup requirements
	Prerequisites []string `yaml:"prerequisites,omitempty"`
	// Steps define the test execution steps
	Steps []TestStep `yaml:"steps"`
	// Cleanup defines teardown steps
	Cleanup []TestStep `yaml:"cleanup,omitempty"`
	// Timeout for this specific scenario
	Timeout time.Duration `yaml:"timeout,omitempty"`
	// Tags for additional categorization
	Tags []string `yaml:"tags,omitempty"`
	// Skip indicates whether this scenario should be skipped
	Skip bool `yaml:"skip,omitempty"`
	// Pending marks the scenario as the specification of a feature that
	// does not exist yet: "<slice>: <reason>", the issue whose pull request
	// makes it pass and why it cannot pass before. A pending scenario is
	// decoded strictly and validated, but not run unless the run includes
	// pending scenarios or names it; its core_* tools need not exist yet.
	// One that runs and passes fails the run until the marker is removed.
	Pending string `yaml:"pending,omitempty"`
	// PreConfiguration defines muster instance setup
	PreConfiguration *MusterPreConfiguration `yaml:"pre_configuration,omitempty"`
	// InstanceLogs asserts on the stdout/stderr the muster serve instance
	// produced over the whole scenario, and is the only expectation kind that
	// sees the instance side of a behavior -- e.g. that a credential never
	// reached the logs. It is evaluated once, after the last step and cleanup
	// step ran; while a contains or occurrences expectation is unmet the
	// runner first reads up to ten more seconds of output, so a line logged
	// by work a step started in the background is seen.
	InstanceLogs *InstanceLogExpectation `yaml:"instance_logs,omitempty"`
	// ProtocolVersion is the MCP revision the scenario's clients ask the
	// muster instance for: api.ClientProtocolVersion when empty, or
	// api.MultiRoundTripProtocolVersion, which a step answering elicitations
	// needs.
	ProtocolVersion string `yaml:"protocol_version,omitempty"`
}

// InstanceLogExpectation defines what the captured muster serve output must and
// must not contain or match once the scenario has run. At least one list must
// be set.
type InstanceLogExpectation struct {
	// Contains lists substrings the combined stdout+stderr must include.
	Contains []string `yaml:"contains,omitempty"`
	// NotContains lists substrings the combined stdout+stderr must not include.
	NotContains []string `yaml:"not_contains,omitempty"`
	// NotMatches lists RE2 regular expressions no part of the combined
	// stdout+stderr may match: a credential asserted absent by its shape (a
	// JWT is two dot-joined base64url JSON segments) rather than by a prefix
	// any random identifier can contain.
	NotMatches []string `yaml:"not_matches,omitempty"`
	// NotContainsIssuedCredentials asserts that no credential the scenario's
	// mock OAuth servers handed out (authorization codes, access, refresh and
	// ID tokens, minted tokens, DCR registration tokens) and not the harness's
	// own bearer appears verbatim in the combined stdout+stderr: an exact
	// check for opaque credentials a shape cannot describe.
	NotContainsIssuedCredentials bool `yaml:"not_contains_issued_credentials,omitempty"`
	// Occurrences maps a substring to the exact number of lines of the
	// combined stdout+stderr that must contain it. It is the assertion for
	// behaviour that has to happen once and only once -- a lifecycle action
	// the reconciler must not repeat on its resync ticks -- which contains
	// and not_contains cannot express between them.
	Occurrences map[string]int `yaml:"occurrences,omitempty"`
}

// MusterPreConfiguration defines how to pre-configure an muster serve instance
type MusterPreConfiguration struct {
	// Fixture names a committed, generated set of definitions the instance
	// boots from before the scenario's own (the installation-shaped "scale"
	// fixture, internal/testing/fixtures/scale). The fixture's servers,
	// workflows and mock authorization servers come first; the scenario's
	// entries are appended, or overlay a fixture entry of the same name.
	Fixture string `yaml:"fixture,omitempty"`
	// MCPServers defines MCP server configurations to load
	MCPServers []MCPServerConfig `yaml:"mcp_servers,omitempty"`
	// Workflows defines workflow definitions to load
	Workflows []WorkflowConfig `yaml:"workflows,omitempty"`

	// Services defines service instance definitions to load
	Services []ServiceConfig `yaml:"services,omitempty"`
	// MainConfig defines the main muster configuration
	MainConfig *MainConfig `yaml:"main_config,omitempty"`

	// MockOAuthServers defines mock OAuth servers to start for testing
	MockOAuthServers []MockOAuthServerConfig `yaml:"mock_oauth_servers,omitempty"`

	// MusterBroker configures muster's RFC 8693 token exchange at /oauth/token:
	// JWT mode (muster signs issued tokens) plus the trusted issuers whose
	// subject/actor tokens the exchange validates.
	MusterBroker *MusterBrokerConfig `yaml:"muster_broker,omitempty"`

	// ProviderApps configures aggregator.providerApps, each App backed by a
	// mock OAuth server: its issuer, /authorize and /token endpoints and
	// client_id. A person grants an App with core_auth_login app=<name>.
	ProviderApps []ProviderAppTestConfig `yaml:"provider_apps,omitempty"`

	// Storage selects the store backend the instance runs on. Absent means
	// memory: every store dies with the process. See StorageConfig.
	Storage *StorageConfig `yaml:"storage,omitempty"`

	// Mode selects where the instance reads its definitions from:
	// "filesystem" (default) writes them into the instance's config
	// directory; "kubernetes" applies them as MCPServer and Workflow CRs to
	// the run's k8senv API server and runs muster serve in Kubernetes mode
	// against it -- informers, reconciler and boot pass included. Needs a
	// binary built with -tags k8senv and the kine and kube-apiserver
	// binaries (see controlPlaneBinaries); without them the scenario is
	// reported as skipped.
	Mode string `yaml:"mode,omitempty"`

	// APIServer shapes the instance's view of the API server in Kubernetes
	// mode. Absent means reachable from the start.
	APIServer *APIServerConfig `yaml:"apiserver,omitempty"`

	// Intervals selects the schedule of the instance's lifecycle timers:
	// "short" (default) runs them in seconds through environment knobs;
	// "production" keeps the timers the controllable clock reaches on their
	// production defaults, for scenarios that move time with
	// test_advance_clock instead. See IntervalsShort and IntervalsProduction.
	Intervals string `yaml:"intervals,omitempty"`

	// The durable-runs environment; see types_durable.go.
	DurableEnvironment `yaml:",inline"`
}

// APIServerConfig describes how the API server behaves towards a
// Kubernetes-mode instance. The harness relays every request through a TCP
// proxy it owns, so the API server can be absent for one instance while the
// others keep it.
type APIServerConfig struct {
	// ReachableAfter keeps the API server unreachable for this long after
	// muster serve was started: connects are refused until then, the way a
	// kube-apiserver that is still coming up refuses. For "the API server is
	// late at start" scenarios. Requires mode kubernetes.
	ReachableAfter time.Duration `yaml:"reachable_after,omitempty"`
}

// StorageConfig selects the store backend a scenario's muster serve instance
// runs on. With type valkey the harness starts an in-process Valkey stand-in
// (miniredis) per instance and points muster's oauth.server.storage at it, so
// the session auth store, the capability store, the OAuth token, state and
// client credential stores and the OAuth server's own store outlive the
// process the way an installation's do -- and survive test_restart_instance.
type StorageConfig struct {
	// Type is "memory" (default) or "valkey".
	Type string `yaml:"type,omitempty"`
	// StartDelay makes the Valkey stand-in answer only this long after muster
	// serve was started: until then a connect is refused, the way a Valkey
	// pod that is not scheduled yet refuses. For "Valkey is late at start"
	// scenarios; requires type valkey.
	StartDelay time.Duration `yaml:"start_delay,omitempty"`
}

// MusterBrokerConfig configures muster's self-issued RFC 8693 token exchange
// for a test instance: JWT mode and trusted issuers, resolving mock-server
// references to live issuer/JWKS URLs at instance startup.
type MusterBrokerConfig struct {
	// TrustedIssuers lists the issuers whose subject/actor tokens muster's
	// exchange will validate (against each referenced mock server's JWKS).
	TrustedIssuers []BrokerTrustedIssuerConfig `yaml:"trusted_issuers"`

	// Clients seeds confidential broker clients (tokenExchangeBroker.
	// brokerClients + clientAudiences): the harness writes each secret to a
	// file in the instance's config directory and points muster at it.
	// test_broker_token_exchange presents them with client_id/client_secret.
	Clients []BrokerClientTestConfig `yaml:"clients,omitempty"`

	// GrantTargets maps an audience to the mock OAuth server whose grants
	// the broker releases (tokenExchangeBroker.targets.<audience>.grantIssuer
	// = that server's issuer URL). The referenced server must be the pinned
	// authorization server of an MCPServer with grant_scope: subject.
	GrantTargets map[string]BrokerGrantTargetConfig `yaml:"grant_targets,omitempty"`
}

// BrokerClientTestConfig is one confidential broker client of a test
// instance and the audiences it may request.
type BrokerClientTestConfig struct {
	ClientID     string   `yaml:"client_id"`
	ClientSecret string   `yaml:"client_secret"`
	Audiences    []string `yaml:"audiences"`
}

// BrokerGrantTargetConfig references the mock OAuth server a broker grant
// target releases grants from.
type BrokerGrantTargetConfig struct {
	OAuthServerRef string `yaml:"oauth_server_ref"`

	// SubjectIssuerRefs name the mock OAuth servers whose subject tokens
	// may release the grant (tokenExchangeBroker.targets.<audience>.
	// subjectIssuers). Empty keeps muster's default: its own issuer.
	SubjectIssuerRefs []string `yaml:"subject_issuer_refs,omitempty"`
}

// ProviderAppTestConfig is one provider App of a test instance, backed by a
// mock OAuth server.
type ProviderAppTestConfig struct {
	Name           string `yaml:"name"`
	OAuthServerRef string `yaml:"oauth_server_ref"`
	Scopes         string `yaml:"scopes,omitempty"`
}

// BrokerTrustedIssuerConfig references a mock OAuth server as a trusted issuer for
// muster's broker and carries the per-issuer subject and typ settings.
type BrokerTrustedIssuerConfig struct {
	// OAuthServerRef references the mock OAuth server (by name) whose JWKS and
	// issuer URL muster should trust. The referenced server is forced to sign
	// tokens and serve TLS.
	OAuthServerRef string `yaml:"oauth_server_ref"`
	// AllowedAudiences lists accepted aud values. When empty, muster binds tokens
	// from this issuer to its own issuer as the default audience (anti-replay).
	// Set it (e.g. to the client_id) to accept ID tokens whose aud is the client.
	AllowedAudiences []string `yaml:"allowed_audiences,omitempty"`
	// SubjectClaim names the claim that becomes the canonical subject. Optional.
	SubjectClaim string `yaml:"subject_claim,omitempty"`
	// AcceptedTypHeaders lists accepted JWT typ headers. Use [""] for Dex-style
	// ID tokens that carry no typ header. Empty keeps the RFC 9068 default.
	AcceptedTypHeaders []string `yaml:"accepted_typ_headers,omitempty"`
}

// MCPServerConfig represents an MCP server configuration
type MCPServerConfig struct {
	// Name is the unique identifier for the MCP server
	Name string `yaml:"name"`
	// Labels are written to the MCPServer definition's metadata.labels, the
	// way a chart labels the resources it ships (e.g.
	// agent-platform.giantswarm.io/tool-group), so scenarios can exercise
	// label-based toolset presets.
	Labels map[string]string `yaml:"labels,omitempty"`
	// Config contains the server-specific configuration (can include tools for mock servers)
	Config map[string]interface{} `yaml:"config"`
	// Namespace applies the server's MCPServer in the namespace of the named
	// organization (pre_configuration.organizations) instead of the
	// instance's own, so only that organization's principal sees its tools.
	Namespace string `yaml:"namespace,omitempty"`
}

// WorkflowConfig represents a workflow configuration
type WorkflowConfig struct {
	// Name is the unique identifier for the workflow
	Name string `yaml:"name"`
	// Labels are written to the Workflow CRD's metadata.labels. They are
	// propagated onto the workflow's execution tool and are filterable by the
	// discovery tier (filter_tools labels facet).
	Labels map[string]string `yaml:"labels,omitempty"`
	// Config contains the workflow definition
	Config map[string]interface{} `yaml:"config"`
}

// ServiceConfig represents a service instance configuration
type ServiceConfig struct {
	// Name is the unique identifier for the service instance
	Name string `yaml:"name"`
	// Config contains the service instance definition
	Config map[string]interface{} `yaml:"config"`
}

// MainConfig represents the main muster configuration
type MainConfig struct {
	// Config contains the main configuration
	Config map[string]interface{} `yaml:"config"`
}

// MusterInstance represents a managed muster serve instance
type MusterInstance struct {
	// ID is the unique identifier for this instance
	ID string
	// ConfigPath is the path to the temporary configuration directory
	ConfigPath string
	// Port is the port the instance is listening on
	Port int
	// MetricsPort is the port the instance serves its Prometheus /metrics
	// endpoint on. The harness always enables the prometheus exporter so
	// scenarios can assert on exported metrics (see test_scrape_metrics).
	MetricsPort int
	// Endpoint is the full MCP endpoint URL
	Endpoint string
	// Process is the running muster serve process
	Process *os.Process
	// StartTime when the instance was started
	StartTime time.Time
	// Logs contains the collected stdout and stderr from the instance
	Logs *InstanceLogs
	// ExpectedTools contains the list of tools expected to be available from MCP servers
	ExpectedTools []string
	// ExpectedFamilyMembers maps each family-grouped tool in ExpectedTools to
	// the MCP servers it is expected on. WaitForReady waits until the tool's
	// describe_tool trailer lists every one of them, not only its first.
	ExpectedFamilyMembers map[string][]string
	// ExpectedMCPServers contains the list of MCP server names expected to be registered.
	// This includes OAuth-protected servers which may be in "auth_required" state.
	// Used by WaitForReady to ensure servers are registered before tests run.
	ExpectedMCPServers []string
	// MockHTTPServers contains references to mock HTTP servers started for this instance
	MockHTTPServers map[string]*MockHTTPServerInfo
	// MockOAuthServers contains references to mock OAuth servers started for this instance
	MockOAuthServers map[string]*MockOAuthServerInfo
	// MusterOAuthAccessToken is the access token for authenticating with muster's OAuth server.
	// Kubernetes scenarios use their ServiceAccount token unless muster uses a mock OAuth server.
	// The test framework uses this token to authenticate with muster without a browser flow.
	MusterOAuthAccessToken string
	MusterOAuthSubject     string
	// MusterOAuthRefreshToken is the refresh token from the last OAuth code exchange.
	// Used by handleSimulateMusterReauth to obtain a new access token without re-registering.
	MusterOAuthRefreshToken string
	// MusterOAuthClientID is the registered client ID from the last OAuth flow.
	// Used by handleSimulateMusterReauth for the refresh token grant.
	MusterOAuthClientID     string
	MusterOAuthAssertionKey *ecdsa.PrivateKey `json:"-" yaml:"-"`
	// ValkeyAddr is the address of the instance's Valkey stand-in when the
	// scenario runs on valkey storage, "" on memory.
	ValkeyAddr string
	// Mode is the definition source the instance runs on: ModeFilesystem or
	// ModeKubernetes.
	Mode string
	// Namespace is the instance's own namespace on the run's k8senv API
	// server in Kubernetes mode, "" in filesystem mode.
	Namespace string
	// KubeconfigPath is the kubeconfig muster serve was given in Kubernetes
	// mode; it points at the instance's API server proxy.
	KubeconfigPath string
	// APIServerAddr is the address of the instance's API server proxy in
	// Kubernetes mode, "" in filesystem mode.
	APIServerAddr string
	// Intervals is the schedule the instance's timers run on: IntervalsShort
	// or IntervalsProduction.
	Intervals string
	// ClockSocketPath is the Unix socket muster serve exposes its clock
	// control on (MUSTER_TEST_CLOCK); test_advance_clock and test_wait_idle
	// talk to it.
	ClockSocketPath string
	// ClockStart is the instant pre_configuration.clock.start froze the
	// instance's clock at; zero when it follows the system time.
	ClockStart time.Time
	// ClockOffset is how far the scenario has advanced the instance's clock.
	// A restarted process starts at it (MUSTER_TEST_CLOCK_OFFSET), so time
	// never goes back.
	ClockOffset time.Duration
	// ReplicaID is the MUSTER_REPLICA_ID of the instance's own process,
	// replica-0 in Kubernetes mode (the identity it holds a Lease as), ""
	// in filesystem mode.
	ReplicaID string
	// ServeBinaryPath is the binary the instance's own process runs when it
	// is not the binary under test (pre_configuration.upgrade_from until
	// test_upgrade_instance), "" for the binary under test.
	ServeBinaryPath string
	// Replicas are the instance's further muster serve processes,
	// replica 1 onwards, when pre_configuration.replicas runs more than one;
	// the instance's own fields above are replica 0's.
	Replicas []*ReplicaInstance
}

// MockHTTPServerInfo contains information about a running mock HTTP server
type MockHTTPServerInfo struct {
	// Name is the name of the MCP server
	Name string
	// Port is the port the mock HTTP server is listening on
	Port int
	// Transport is the transport type (sse or streamable-http)
	Transport string
	// Endpoint is the full URL endpoint for the server
	Endpoint string
}

// MockOAuthServerConfig defines a mock OAuth server for testing
type MockOAuthServerConfig struct {
	// Name is the unique identifier for this OAuth server
	Name string `yaml:"name"`

	// Profile selects the bundle of behaviours of a named authorization
	// server -- "github", "dex" or "pro" (mock.Profile) -- so a scenario
	// reproduces that server's quirks without listing them one by one. Every
	// flag below that is set overrides the bundle for that flag alone; a flag
	// the bundle switches on is switched off by setting it to false. The
	// bundle also gives the MCP servers that reference this server their
	// defaults (bare 401, subject-scoped grants, a pin with explicit
	// endpoints for github), see MCPServerOAuthConfig.
	Profile string `yaml:"profile,omitempty"`

	// Issuer is the OAuth issuer URL (auto-generated if not specified)
	Issuer string `yaml:"issuer,omitempty"`

	// Scopes are the scopes this OAuth server accepts
	Scopes []string `yaml:"scopes,omitempty"`

	// AutoApprove automatically approves authentication requests
	AutoApprove bool `yaml:"auto_approve,omitempty"`

	// PKCERequired enforces PKCE flow
	PKCERequired bool `yaml:"pkce_required,omitempty"`

	// TokenLifetime is how long tokens are valid (e.g., "1h", "30m")
	TokenLifetime string `yaml:"token_lifetime,omitempty"`

	// ClientID is the expected OAuth client ID
	ClientID string `yaml:"client_id,omitempty"`

	// ClientSecret is the expected OAuth client secret
	ClientSecret string `yaml:"client_secret,omitempty"`

	// SimulateError can simulate error conditions
	SimulateError string `yaml:"simulate_error,omitempty"`

	// UseMockClock enables a mock clock for testing token expiry
	// When true, the test_advance_oauth_clock tool can be used to
	// advance time without waiting
	UseMockClock bool `yaml:"use_mock_clock,omitempty"`

	// UseAsMusterOAuthServer configures this mock OAuth server as muster's
	// OAuth server (aggregator.oauthServer), enabling SSO token forwarding
	// tests where muster itself requires OAuth authentication.
	// When true, the aggregator will be configured with oauthServer.enabled=true
	// and the issuer will be set to this mock server's URL.
	UseAsMusterOAuthServer bool `yaml:"use_as_muster_oauth_server,omitempty"`

	// DexConnectorID sets muster's dex.connectorId when this server is
	// muster's OAuth server: the connector muster's sign-ins go to unless a
	// sign-in names another, as on an installation that skips Dex's chooser.
	DexConnectorID string `yaml:"dex_connector_id,omitempty"`

	// DexIdentityCheckConnectors sets muster's dex.identityCheckConnectors
	// when this server is muster's OAuth server: the connectors besides
	// DexConnectorID that muster's sign-in check may sign in through.
	DexIdentityCheckConnectors []string `yaml:"dex_identity_check_connectors,omitempty"`

	// TrustedIssuers configures RFC 8693 token exchange support.
	// When configured, this OAuth server can exchange tokens from the listed
	// issuers for tokens valid on this server. This enables cross-cluster SSO testing.
	// Each entry maps a connector_id to a trusted OAuth server name.
	TrustedIssuers []TrustedIssuerConfig `yaml:"trusted_issuers,omitempty"`

	// UseTLS enables HTTPS mode with a self-signed certificate.
	// This is required for OAuth servers used as token exchange targets,
	// since RFC 8693 token exchange endpoints must use HTTPS for security.
	// Note: This is automatically set to true when UseAsMusterOAuthServer is true.
	UseTLS bool `yaml:"use_tls,omitempty"`

	// SignTokens makes this server issue ES256-signed tokens and serve a real
	// JWKS, so muster's broker can validate its tokens as a trusted issuer.
	// Automatically enabled (with UseTLS) when referenced by muster_broker.
	SignTokens bool `yaml:"sign_tokens,omitempty"`

	// SupportsCIMD advertises client_id_metadata_document_supported in the
	// AS metadata (CIMD URLs are accepted as client_id).
	SupportsCIMD bool `yaml:"supports_cimd,omitempty"`

	// SupportsDCR advertises a registration_endpoint and serves RFC 7591
	// Dynamic Client Registration. Unset follows the profile.
	SupportsDCR *bool `yaml:"supports_dcr,omitempty"`

	// RequireRegisteredClient makes the token endpoint reject client_ids
	// that are neither the configured client_id nor DCR-registered —
	// mimicking DCR-only authorization servers ("Client Not Registered").
	// Unset follows the profile.
	RequireRegisteredClient *bool `yaml:"require_registered_client,omitempty"`

	// RejectRegistrationScope makes the registration endpoint reject RFC 7591
	// requests that carry a scope member with invalid_client_metadata —
	// mimicking authorization servers (e.g. Miro's) that reject scopes they
	// don't know instead of ignoring them.
	RejectRegistrationScope bool `yaml:"reject_registration_scope,omitempty"`

	// AuthorizeAcceptsAnyClient makes the authorization endpoint skip its
	// client_id check so only the token endpoint enforces registration —
	// mimicking authorization servers whose authorize responses reveal
	// nothing about an unknown client. Muster's pre-challenge registration
	// probe cannot detect a lost registration on such a server; the token
	// endpoint's invalid_client has to.
	AuthorizeAcceptsAnyClient bool `yaml:"authorize_accepts_any_client,omitempty"`

	// AdvertiseIssParameter advertises
	// authorization_response_iss_parameter_supported in the AS metadata. A
	// callback without an `iss` parameter must then be refused.
	AdvertiseIssParameter bool `yaml:"advertise_iss_parameter,omitempty"`

	// OmitTokenScope leaves `scope` out of the token responses, as Dex does
	// (RFC 6749 §5.1 allows it when the granted scope is the requested one).
	// Unset follows the profile.
	OmitTokenScope *bool `yaml:"omit_token_scope,omitempty"`

	// OmitDiscovery serves no RFC 8414 / OIDC discovery document, as GitHub
	// does; muster then needs a pin with explicit endpoints. Unset follows
	// the profile.
	OmitDiscovery *bool `yaml:"omit_discovery,omitempty"`

	// OmitTokenExpiry leaves `expires_in` out of the token responses, as
	// GitHub does. Unset follows the profile.
	OmitTokenExpiry *bool `yaml:"omit_token_expiry,omitempty"`

	// OmitRegistrationClientURI leaves registration_client_uri and
	// registration_access_token out of RFC 7591 registration responses, as
	// the MCP TypeScript SDK's authorization server does. Unset follows the
	// profile.
	OmitRegistrationClientURI *bool `yaml:"omit_registration_client_uri,omitempty"`

	// ForgetRegistrationsOnRestart makes test_restart_mock_oauth_server drop
	// every RFC 7591 registration, as a server with an in-memory client store
	// does. Unset follows the profile.
	ForgetRegistrationsOnRestart *bool `yaml:"forget_registrations_on_restart,omitempty"`
}

// TrustedIssuerConfig defines a trusted issuer for RFC 8693 token exchange
type TrustedIssuerConfig struct {
	// ConnectorID is the identifier used in the token exchange request
	// to specify which connector to use (maps to audience in RFC 8693)
	ConnectorID string `yaml:"connector_id"`

	// OAuthServerRef references the mock OAuth server by name whose tokens
	// should be accepted for exchange
	OAuthServerRef string `yaml:"oauth_server_ref"`
}

// MCPServerOAuthConfig defines OAuth protection for an MCP server in tests
type MCPServerOAuthConfig struct {
	// Required indicates this server requires OAuth authentication. With
	// MockOAuthServerRef set and Required false the mock starts anonymous --
	// the old pod of a backend being rolled over to OAuth -- and
	// test_set_mock_server_auth flips it.
	Required bool `yaml:"required"`

	// MockOAuthServerRef references a mock OAuth server by name
	MockOAuthServerRef string `yaml:"mock_oauth_server_ref"`

	// GrantScope, when set, pins the referenced mock OAuth server as the
	// MCPServer's authorization server (spec.auth.authorizationServer) with
	// this grantScope. "subject" files the grant under the person, so any
	// session of the same subject reuses it and a logout revokes it for all
	// of them -- the GitHub-style connector configuration.
	GrantScope string `yaml:"grant_scope,omitempty"`

	// AuthGrantScope sets spec.auth.grantScope (with spec.auth.type oauth)
	// and pins nothing: the aggregator discovers the authorization server
	// from the backend's RFC 9728 metadata, and "subject" files the grant of
	// that discovered issuer under the person -- the connector the developer
	// portal registers. Combined with GrantScope it applies to the pinned
	// issuer as well.
	AuthGrantScope string `yaml:"auth_grant_scope,omitempty"`

	// OmitResourceMetadata makes the mock backend publish no RFC 9728
	// resource metadata (bare 401 challenge, no well-known document), so the
	// aggregator learns the issuer only from the pin -- see
	// mock.ProtectedMCPServerConfig.OmitResourceMetadata. Unset follows the
	// referenced mock OAuth server's profile (true for github).
	OmitResourceMetadata *bool `yaml:"omit_resource_metadata,omitempty"`

	// PinIdentityPath, appended to the referenced mock OAuth server's issuer
	// URL, is the identity the pin files the grant under instead of that
	// issuer -- a GitHub App pinned under https://github.com/apps/<slug>.
	// Implies the pin; needs the server's endpoints (pin_endpoints_ref, or a
	// profile that implies them) and, for a callback that carries `iss` to
	// complete, expected_issuer_ref naming the server.
	PinIdentityPath string `yaml:"pin_identity_path,omitempty"`

	// ExpectedIssuerRef names the mock OAuth server whose issuer URL the pin
	// carries as spec.auth.authorizationServer.expectedIssuer: the issuer the
	// server puts in the RFC 9207 `iss` parameter (test_simulate_oauth_callback
	// with send_iss: true) when the pinned identity differs from it. Implies
	// the pin.
	ExpectedIssuerRef string `yaml:"expected_issuer_ref,omitempty"`

	// AdvertisedIssuerRef names the mock OAuth server the backend's RFC 9728
	// metadata lists as its authorization server, while tokens are still
	// validated against MockOAuthServerRef -- a backend that accepts tokens
	// from an authorization server other than the one it advertises (muster's
	// own /mcp trusts its IdP's tokens but names muster's OAuth server).
	AdvertisedIssuerRef string `yaml:"advertised_issuer_ref,omitempty"`

	// PinAuthorizationServer pins MockOAuthServerRef as the MCPServer's
	// authorization server (spec.auth.authorizationServer.issuer, with Scope
	// as scopes) without a grant scope; GrantScope implies it. Unset follows
	// the referenced mock OAuth server's profile (a github server is pinned
	// with its endpoints and grant_scope subject).
	PinAuthorizationServer *bool `yaml:"pin_authorization_server,omitempty"`

	// PinEndpointsRef names the mock OAuth server whose authorize and token
	// endpoints the pin carries as authorizationEndpoint/tokenEndpoint (the
	// GitHub shape: explicit endpoints, no discovery) -- possibly a different
	// server than the pinned issuer. A github-profile server names itself.
	PinEndpointsRef string `yaml:"pin_endpoints_ref,omitempty"`

	// Scope is the required OAuth scope
	Scope string `yaml:"scope,omitempty"`

	// TrustIssuerRef makes this backend validate bearer tokens as JWTs signed
	// by the referenced mock OAuth server (against its JWKS) instead of the
	// mock OAuth server's opaque-token check. Used to prove a downstream
	// accepts a forwarded dex-issued token end-to-end. muster is never a
	// token issuer, so there is no option to trust muster's JWKS.
	TrustIssuerRef string `yaml:"trust_issuer_ref,omitempty"`

	// ExpectedAudience is the aud the forwarded token must carry when
	// TrustIssuerRef is set. Empty accepts any audience.
	ExpectedAudience string `yaml:"expected_audience,omitempty"`
}

// tokenCapable reports whether the mock backend can validate bearer tokens:
// it requires them, or it names a validator (an authorization server whose
// tokens it accepts, or an issuer whose JWTs it verifies) and may start
// anonymous to be flipped later by test_set_mock_server_auth.
func (c *MCPServerOAuthConfig) tokenCapable() bool {
	return c.Required || c.MockOAuthServerRef != "" || c.TrustIssuerRef != ""
}

// MockOAuthServerInfo contains info about a running mock OAuth server
type MockOAuthServerInfo struct {
	// Name is the unique identifier for this OAuth server
	Name string
	// Port is the port the OAuth server is listening on
	Port int
	// IssuerURL is the OAuth issuer URL
	IssuerURL string
	// Profile is the authorization-server profile the scenario selected for
	// this server ("" for the well-behaved default), see mock.Profile.
	Profile string
	// AccessToken is a pre-generated access token for test framework authentication.
	// This is only set when the OAuth server is used as muster's OAuth server
	// (UseAsMusterOAuthServer=true), allowing the test framework to authenticate
	// with muster without implementing the full OAuth browser flow.
	AccessToken string
	// IDToken is the ID token from the OAuth response.
	// This is used for SSO token forwarding tests.
	IDToken string
	// UseAsMusterOAuthServer indicates this OAuth server is used as muster's OAuth server.
	UseAsMusterOAuthServer bool
}

// InstanceLogs contains the captured logs from an muster instance
type InstanceLogs struct {
	// Stdout contains the standard output
	Stdout string
	// Stderr contains the standard error output
	Stderr string
	// Combined contains both stdout and stderr in chronological order
	Combined string
}

// MusterInstanceManager manages muster serve instances for testing
type MusterInstanceManager interface {
	// CreateInstance creates a new muster serve instance with the given configuration.
	// The logger parameter allows scenario-specific logging with prefixes for parallel execution.
	CreateInstance(ctx context.Context, scenarioName string, config *MusterPreConfiguration, logger TestLogger) (*MusterInstance, error)
	// DestroyInstance stops and cleans up an muster serve instance.
	// The logger parameter allows scenario-specific logging with prefixes for parallel execution.
	DestroyInstance(ctx context.Context, instance *MusterInstance, logger TestLogger) error
	// WaitForReady waits for an instance to be ready to accept connections.
	// The logger parameter allows scenario-specific logging with prefixes for parallel execution.
	WaitForReady(ctx context.Context, instance *MusterInstance, logger TestLogger) error
	// InstanceExitStatus reports whether the instance's muster serve process has
	// already exited, and with what result. Used to distinguish "step failed
	// against a live instance" from "the instance died mid-scenario" in failure
	// reports.
	InstanceExitStatus(instance *MusterInstance) (exited bool, waitErr error)
	// RestartInstance stops the instance's muster serve process and starts it
	// again on the same configuration, ports and environment while the
	// instance's Valkey stand-in and mock servers keep running; returns once
	// the new process is ready. The state a pod finds after a rollout.
	RestartInstance(ctx context.Context, instance *MusterInstance, logger TestLogger) error
	// StopValkey takes the instance's Valkey stand-in off its port, data kept;
	// StartValkey brings it back. Both fail for an instance on memory storage.
	StopValkey(instanceID string) error
	StartValkey(instanceID string) error
	// SetAPIServerReachable closes or opens the proxy between a
	// Kubernetes-mode instance and the run's API server: closed, muster's
	// watches end and its next request is refused; open again, they resume.
	// Fails for a filesystem-mode instance.
	SetAPIServerReachable(instanceID string, reachable bool) error
	// PatchCR applies a JSON merge patch to a CR of the instance's namespace
	// (kind MCPServer or Workflow) and returns the object as the API server
	// stores it afterwards. Fails for a filesystem-mode instance.
	PatchCR(ctx context.Context, instanceID, kind, name string, patch map[string]interface{}) (map[string]interface{}, error)
	// GetCR reads a CR of the instance's namespace as the API server stores
	// it -- metadata, spec and the status muster wrote. Fails for a
	// filesystem-mode instance.
	GetCR(ctx context.Context, instanceID, kind, name string) (map[string]interface{}, error)
	// ServeBinary returns the muster binary the run's instances serve with,
	// resolved once per manager.
	ServeBinary() (ServeBinary, error)
}

// TestStep defines a single step within a test scenario
type TestStep struct {
	// ID is the step identifier
	ID string `yaml:"id"`
	// Description explains what the step does
	Description string `yaml:"description,omitempty"`
	// Tool is the MCP tool to invoke
	Tool string `yaml:"tool"`
	// Args are the tool arguments as a map
	Args map[string]interface{} `yaml:"args"`
	// Expected defines the expected outcome
	Expected TestExpectation `yaml:"expected"`
	// Retry is not supported and is rejected at load time by validateStep.
	// It is kept as a field so that a scenario declaring retry fails with an
	// explanation instead of having the key silently dropped by the
	// non-strict YAML decode. The runner never read it, so a step declaring
	// retry got exactly one attempt while reading as if it polled. Poll for
	// eventually-consistent state with expected.wait_for_state instead.
	Retry map[string]interface{} `yaml:"retry,omitempty"`
	// Timeout for this specific step
	Timeout time.Duration `yaml:"timeout,omitempty"`
	// MaxDuration fails the step when its single invocation took longer --
	// the assertion for "this request is not held for background work"
	// (a session's first request answering while its SSO fan-out runs). It
	// is judged on the invocation itself, so it cannot be combined with
	// expected.wait_for_state, whose polling would count towards it.
	MaxDuration time.Duration `yaml:"max_duration,omitempty"`
	// AsUser specifies which user session to execute this step as.
	// For multi-user testing scenarios. If not set, uses the current user.
	AsUser string `yaml:"as_user,omitempty"`
	// Headers are HTTP headers sent on this step's requests to the muster
	// instance (e.g. X-Muster-Toolset). They apply to this step only, on the
	// same client and session as the surrounding steps, which is what lets a
	// scenario prove per-request evaluation: two steps on one session with
	// different headers, or a step without any.
	Headers map[string]string `yaml:"headers,omitempty"`
	// Elicitation is the person's answer to the URL mode elicitations the
	// step's call is answered with: accept, decline or cancel. The step's
	// requests declare elicitation.url, every URL elicitation of an
	// input_required answer gets this action, and the call is retried with
	// the echoed requestState; the expectations judge the retry's result. A
	// step that sets it fails when the call asks for no input. accept tells
	// muster the person is done on the page, so a muster sign-in that did not
	// complete makes the retry wait for it.
	Elicitation mcp.ElicitationResponseAction `yaml:"elicitation,omitempty"`
	// Replica is the replica of the instance the step's call goes to when
	// pre_configuration.replicas runs more than one; 0, the first, when
	// unset.
	Replica *int `yaml:"replica,omitempty"`
	// AsPrincipal calls muster as the principal of the named organization
	// (pre_configuration.organizations) instead of as a person.
	AsPrincipal string `yaml:"as_principal,omitempty"`
}

// TestExpectation defines what result is expected from a test step
type TestExpectation struct {
	// Success indicates whether the tool call should succeed
	Success bool `yaml:"success"`
	// ErrorContains checks if error message contains specific text
	ErrorContains []string `yaml:"error_contains,omitempty"`
	// Contains checks if response contains specific text
	Contains []string `yaml:"contains,omitempty"`
	// NotContains checks if response does not contain specific text
	NotContains []string `yaml:"not_contains,omitempty"`
	// JSONPath allows checking specific JSON response fields
	JSONPath map[string]interface{} `yaml:"json_path,omitempty"`
	// JSONPathMax bounds numeric JSON response fields from above: each path
	// must resolve to a number no greater than the given limit. It is how a
	// scenario states a budget -- bytes on the wire, commands per call,
	// milliseconds -- and a failing budget names the path, the measured value
	// and the limit.
	JSONPathMax map[string]float64 `yaml:"json_path_max,omitempty"`
	// StatusCode is not supported and is rejected at load time by
	// validateStep. It is kept as a field so that a scenario declaring
	// status_code fails with an explanation instead of having the key silently
	// dropped by the non-strict YAML decode. Assert an HTTP status that a test
	// tool reports in its payload with JSONPath instead.
	StatusCode int `yaml:"status_code,omitempty"`
	// WaitForState enables polling for state changes with timeout
	WaitForState time.Duration `yaml:"wait_for_state,omitempty"`
}

// TestSuiteResult represents the overall result of test suite execution
type TestSuiteResult struct {
	// StartTime when test execution began
	StartTime time.Time `json:"start_time"`
	// EndTime when test execution completed
	EndTime time.Time `json:"end_time"`
	// Duration of test execution
	Duration time.Duration `json:"duration"`
	// TotalScenarios is the total number of scenarios executed
	TotalScenarios int `json:"total_scenarios"`
	// PassedScenarios is the number of scenarios that passed
	PassedScenarios int `json:"passed_scenarios"`
	// FailedScenarios is the number of scenarios that failed
	FailedScenarios int `json:"failed_scenarios"`
	// SkippedScenarios is the number of scenarios that were skipped
	SkippedScenarios int `json:"skipped_scenarios"`
	// ErrorScenarios is the number of scenarios that had errors
	ErrorScenarios int `json:"error_scenarios"`
	// PendingScenarios is the number of scenarios marked pending that were
	// not run or ran and failed
	PendingScenarios int `json:"pending_scenarios"`
	// ScenarioResults contains individual scenario results
	ScenarioResults []TestScenarioResult `json:"scenario_results"`
	// Configuration used for this test run
	Configuration TestConfiguration `json:"configuration"`
}

// TestScenarioResult represents the result of a single test scenario
type TestScenarioResult struct {
	// Scenario is the scenario that was executed
	Scenario TestScenario `json:"scenario"`
	// Result is the overall result of the scenario
	Result TestResult `json:"result"`
	// StartTime when scenario execution began
	StartTime time.Time `json:"start_time"`
	// EndTime when scenario execution completed
	EndTime time.Time `json:"end_time"`
	// Duration of scenario execution
	Duration time.Duration `json:"duration"`
	// StepResults contains individual step results
	StepResults []TestStepResult `json:"step_results"`
	// Error message if the scenario failed or had an error
	Error string `json:"error,omitempty"`
	// Output from scenario execution
	Output string `json:"output,omitempty"`
	// InstanceLogs contains logs from the muster serve instance
	InstanceLogs *InstanceLogs `json:"instance_logs,omitempty"`
	// HarnessGoroutines is the harness's goroutine dump, taken when a step's
	// call to muster serve never returned (see TestStepResult.Stalled); the
	// instance's own dump is at the end of InstanceLogs.Stderr.
	HarnessGoroutines string `json:"harness_goroutines,omitempty"`
	// HarnessGoroutinesAtOverrun is the harness's goroutine dump taken while
	// a call to muster serve was still running callOverrunGrace past its
	// deadline, so it shows where that call was blocked.
	HarnessGoroutinesAtOverrun string `json:"harness_goroutines_at_overrun,omitempty"`
}

// TestStepResult represents the result of a single test step
type TestStepResult struct {
	// Step is the step that was executed
	Step TestStep `json:"step"`
	// Result is the result of the step
	Result TestResult `json:"result"`
	// StartTime when step execution began
	StartTime time.Time `json:"start_time"`
	// EndTime when step execution completed
	EndTime time.Time `json:"end_time"`
	// Duration of step execution
	Duration time.Duration `json:"duration"`
	// Response from the MCP tool call
	Response interface{} `json:"response,omitempty"`
	// Error message if the step failed
	Error string `json:"error,omitempty"`
	// Stalled reports that the step's last call to muster serve never
	// returned: it ended with context.DeadlineExceeded, its budget spent
	// waiting for the response. The runner then captures goroutine dumps of
	// the instance and the harness (see captureStallDiagnostics).
	Stalled bool `json:"stalled,omitempty"`
}

// TestRunner interface defines the test execution engine
type TestRunner interface {
	// Run executes test scenarios according to the configuration
	Run(ctx context.Context, config TestConfiguration, scenarios []TestScenario) (*TestSuiteResult, error)
}

// MCPTestClient interface defines the MCP client for testing
type MCPTestClient interface {
	// Connect establishes connection to the MCP aggregator
	Connect(ctx context.Context, endpoint string) error
	// ConnectWithAuth establishes connection to the MCP aggregator with an access token.
	// This is used when muster's OAuth server is enabled and requires authentication.
	ConnectWithAuth(ctx context.Context, endpoint, accessToken string) error
	// CallTool invokes an MCP tool with the given args (wrapped through call_tool meta-tool)
	CallTool(ctx context.Context, toolName string, args map[string]interface{}) (interface{}, error)
	// CallToolDirect invokes an MCP tool directly without wrapping through call_tool.
	// Use this for calling meta-tools (list_tools, describe_tool, etc.) that are
	// registered on the MCP server but cannot be dispatched through CallToolInternal.
	CallToolDirect(ctx context.Context, toolName string, args map[string]interface{}) (*mcp.CallToolResult, error)
	// ListTools returns available MCP tools
	ListTools(ctx context.Context) ([]string, error)
	// ListCoreToolsWithSchemas returns muster's core_* tools with their input schemas
	ListCoreToolsWithSchemas(ctx context.Context) ([]mcp.Tool, error)
	// ReadResource reads an MCP resource by URI
	ReadResource(ctx context.Context, uri string) (*mcp.ReadResourceResult, error)
	// InitializeResult returns the negotiated handshake result, or nil when the
	// client is not connected.
	InitializeResult() *mcp.InitializeResult
	// AccessToken returns the bearer this client presents, or "" for an
	// anonymous connection. What lets a client be re-created as the same
	// session after the instance restarted.
	AccessToken() string
	// Close closes the MCP connection
	Close() error
}

// TestScenarioLoader interface defines how test scenarios are loaded
type TestScenarioLoader interface {
	// LoadScenarios loads test scenarios from the given path
	LoadScenarios(configPath string) ([]TestScenario, error)
	// FilterScenarios filters scenarios based on the configuration
	FilterScenarios(scenarios []TestScenario, config TestConfiguration) []TestScenario
}

// TestReporter interface defines how test results are reported
type TestReporter interface {
	// ReportStart is called when test execution begins
	ReportStart(config TestConfiguration)
	// ReportScenarioStart is called when a scenario begins
	ReportScenarioStart(scenario TestScenario)
	// ReportStepResult is called when a step completes
	ReportStepResult(stepResult TestStepResult)
	// ReportScenarioResult is called when a scenario completes
	ReportScenarioResult(scenarioResult TestScenarioResult)
	// ReportSuiteResult is called when all tests complete
	ReportSuiteResult(suiteResult TestSuiteResult)
	// SetParallelMode enables or disables parallel output buffering
	SetParallelMode(parallel bool)
}

// StructuredTestReporter extends TestReporter with methods for structured data access
// This is typically used in MCP server mode where results need to be queried programmatically
type StructuredTestReporter interface {
	TestReporter
	// GetCurrentSuiteResult returns the current test suite result
	GetCurrentSuiteResult() *TestSuiteResult
	// GetScenarioStates returns the current state of all scenarios
	GetScenarioStates() map[string]*ScenarioState
	// GetCurrentResults returns the current scenario results
	GetCurrentResults() []TestScenarioResult
	// GetResultsAsJSON returns the current results as JSON
	GetResultsAsJSON() (string, error)
	// IsVerbose returns whether verbose reporting is enabled
	IsVerbose() bool
	// IsDebug returns whether debug reporting is enabled
	IsDebug() bool
}
