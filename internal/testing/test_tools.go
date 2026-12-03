// Package testing provides test helper tools for BDD test scenarios.
// These tools allow test scenarios to interact with mock infrastructure
// components that run in the test orchestrator process.
package testing

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"

	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/metatools"
	"github.com/giantswarm/muster/v5/internal/testing/mock"

	"github.com/mark3labs/mcp-go/mcp"
)

// defaultTestUser is the user identifier for the implicit "default" user
// session in multi-user BDD test scenarios.
const defaultTestUser = "default"

// Test tool name constants for BDD test scenarios.
const (
	// TestToolSimulateOAuthCallback simulates completing an OAuth flow for testing.
	TestToolSimulateOAuthCallback = "test_simulate_oauth_callback"
	// TestToolInjectToken directly injects an access token for testing.
	TestToolInjectToken = "test_inject_token"
	// TestToolGetOAuthServerInfo returns information about mock OAuth servers.
	TestToolGetOAuthServerInfo = "test_get_oauth_server_info"

	// TestToolForgetOAuthRegistrations makes a mock OAuth server drop every
	// RFC 7591 client registration it holds, the way an authorization server
	// with an in-memory client store forgets its clients when it restarts.
	TestToolForgetOAuthRegistrations = "test_forget_oauth_registrations"
	// TestToolRestartMockOAuthServer replaces a mock OAuth server's process
	// behind its port and issuer; under profile pro (or
	// forget_registrations_on_restart) its RFC 7591 registrations go with the
	// old process.
	TestToolRestartMockOAuthServer = "test_restart_mock_oauth_server"
	// TestToolSetMockOAuthTokenOutage makes a mock OAuth server's token
	// endpoint answer 503 with an HTML page, the way a gateway in front of an
	// authorization server that is down does, until it is cleared.
	TestToolSetMockOAuthTokenOutage = "test_set_mock_oauth_token_outage" //nolint:gosec // a tool name, not a credential
	// TestToolAdvanceOAuthClock advances the mock OAuth server's clock for testing.
	TestToolAdvanceOAuthClock = "test_advance_oauth_clock"
	// TestToolReadAuthStatus reads the auth://status resource to verify auth state.
	TestToolReadAuthStatus = "test_read_auth_status"
	// TestToolRevokeToken revokes a token on the mock OAuth server for testing.
	TestToolRevokeToken = "test_revoke_token"
	// TestToolCreateUser creates a new user session for multi-user testing.
	TestToolCreateUser = "test_create_user"
	// TestToolSwitchUser switches to a different user session for multi-user testing.
	TestToolSwitchUser = "test_switch_user"
	// TestToolListToolsForUser lists tools visible to a specific user.
	TestToolListToolsForUser = "test_list_tools_for_user"
	// TestToolGetCurrentUser returns the current active user name.
	TestToolGetCurrentUser = "test_get_current_user"
	// TestToolSimulateMusterReauth simulates re-authentication to muster with a new token
	// while preserving the session ID. Used to test proactive SSO re-triggering.
	TestToolSimulateMusterReauth = "test_simulate_muster_reauth"
	// TestToolMusterAuthLogin simulates `muster auth login` by completing the OAuth
	// callback to muster's token store. This is required for SSO token forwarding tests.
	TestToolMusterAuthLogin = "test_muster_auth_login"
	// TestToolAddMockTool dynamically adds a tool to a running mock MCP server.
	// This triggers a notifications/tools/list_changed notification to all connected clients.
	TestToolAddMockTool = "test_add_mock_tool"
	// TestToolRemoveMockTool dynamically removes a tool from a running mock MCP server.
	// This triggers a notifications/tools/list_changed notification to all connected clients.
	TestToolRemoveMockTool = "test_remove_mock_tool"
	// TestToolStopMockServer stops a running mock MCP HTTP server while muster
	// keeps its MCPServer definition, so a scenario can drive the server into a
	// failed/unreachable service state (connection refused on the next probe).
	// The port is kept for TestToolStartMockServer.
	TestToolStopMockServer = "test_stop_mock_server"
	// TestToolStartMockServer starts a mock MCP HTTP server stopped with
	// TestToolStopMockServer again, on the port muster knows it by.
	TestToolStartMockServer = "test_start_mock_server"
	// TestToolSetMockServerOutage makes a running mock MCP HTTP server answer
	// its next N requests with a fixed HTTP status (504 by default) and serve
	// normally afterwards: a gateway in front of a healthy server timing out,
	// as opposed to the server being gone (TestToolStopMockServer).
	TestToolSetMockServerOutage = "test_set_mock_server_outage"
	// TestToolCallMetaTool invokes a meta-tool (e.g. filter_tools, describe_tool,
	// list_core_tools) directly on the aggregator MCP server. Meta-tools are
	// registered as first-class MCP tools and are NOT reachable through the
	// call_tool wrapper that the standard scenario path uses, so discovery-tier
	// scenarios need this direct path. The meta-tool's JSON result is parsed and
	// returned so scenarios can assert on it with json_path / contains.
	TestToolCallMetaTool = "test_call_meta_tool"
	// TestToolGetServerInfo returns the protocol version and server capabilities
	// negotiated during the current session's initialize handshake.
	TestToolGetServerInfo = "test_get_server_info"
	// TestToolScrapeMetrics scrapes the instance's Prometheus /metrics endpoint
	// and returns the matching exposition lines, so a scenario can assert on
	// what muster actually exports rather than on internal state. Optional
	// "filter" argument narrows the body to lines containing that substring;
	// without it the whole scrape is returned.
	TestToolScrapeMetrics = "test_scrape_metrics"
	// TestToolSetMCPServerLabels replaces the metadata.labels of an MCPServer
	// definition where muster reads it -- the CR in Kubernetes mode, the file
	// in filesystem mode -- while muster runs: what a chart upgrade or a
	// kubectl label does to the resource, so a scenario can prove that
	// label-based toolset presets follow the live labels without a restart.
	// Args: "server" (required), "labels" (object; empty removes every label).
	TestToolSetMCPServerLabels = "test_set_mcpserver_labels"

	// TestToolResolveAuthRedirect asks core_auth_login for a challenge and
	// follows the muster-hosted start URL one hop, the way a browser would,
	// reporting which mock authorization server the flow is sent to.
	TestToolResolveAuthRedirect = "test_resolve_auth_redirect"
	// TestToolPinMCPServerAuthorizationServer rewrites an MCPServer's
	// spec.auth.authorizationServer in its definition -- the CR in Kubernetes
	// mode, the file in filesystem mode -- (pin a mock server's issuer,
	// optionally another's endpoints; or clear the pin) so the reconciler
	// picks the change up as a definition update.
	TestToolPinMCPServerAuthorizationServer = "test_pin_mcpserver_authorization_server"

	// TestToolRestartInstance stops and starts the scenario's muster serve
	// process on the same configuration while the Valkey stand-in and the
	// mock servers keep running, then reconnects every user client with the
	// bearer it held -- the sessions that lived through a rollout. The steps
	// after it run against the new process without a new sign-in. With
	// crash: true the process is SIGKILLed instead of stopped gracefully: a
	// force-deleted pod, a node lost, an OOM kill.
	TestToolRestartInstance = "test_restart_instance"
	// TestToolStopValkey takes the instance's Valkey stand-in off its port,
	// data kept: a Valkey pod being rescheduled while muster keeps running.
	// Requires pre_configuration.storage.type: valkey.
	TestToolStopValkey = "test_stop_valkey"
	// TestToolStartValkey brings the Valkey stand-in back on its port with
	// its data.
	TestToolStartValkey = "test_start_valkey"

	// TestToolSetAPIServerReachable closes (reachable: false) or opens
	// (reachable: true) the proxy between a Kubernetes-mode instance and the
	// run's API server: the API server gone mid-run, and back. Requires
	// pre_configuration.mode: kubernetes.
	TestToolSetAPIServerReachable = "test_set_apiserver_reachable"
	// TestToolPatchCR applies a JSON merge patch to an object of any kind
	// (MCPServer when unnamed; in the instance's namespace unless the step
	// names one) -- e.g. {spec: {suspended: true}} -- so the reconciler is
	// driven by a real update. Returns the stored object. Requires mode
	// kubernetes.
	TestToolPatchCR = "test_patch_cr"
	// TestToolGetCR reads an object of any kind as the API server stores
	// it, status included, so a scenario can assert on what muster wrote
	// there. Requires mode kubernetes.
	TestToolGetCR = "test_get_cr"

	// TestToolRedeployMockServer replaces a mock MCP server's process behind
	// its port: sessions forgotten, the port never refusing, the tools kept
	// or changed as the step says -- a backend pod replaced behind the same
	// Service, by the same image or by one with other tools.
	TestToolRedeployMockServer = "test_redeploy_mock_server"
	// TestToolSetMockServerAuth flips an OAuth-capable mock MCP server
	// between anonymous and 401-with-metadata while it runs.
	TestToolSetMockServerAuth = "test_set_mock_server_auth"
	// TestToolGetMockServerRejections reports how many requests an
	// OAuth-capable mock MCP server answered with 401, and how many of them
	// presented a bearer past its exp: the backend's own count of what a
	// caller sent it with a dead token.
	TestToolGetMockServerRejections = "test_get_mock_server_rejections"
	// TestToolAdvanceClock moves replica and mock clocks in one jump, firing
	// each due timer once even across many fast harness ticks. Pass step to
	// fire timers at each interval and wait for idle after each landing.
	// Requests exceeding 5000 landings are refused up front.
	TestToolAdvanceClock = "test_advance_clock"
	// TestToolWaitIdle waits until muster serve has nothing queued, running
	// or due on its clock, so a scenario can assert that nothing more
	// happens.
	TestToolWaitIdle = "test_wait_idle"
	// TestToolUpgradeInstance rolls every replica of an instance started on
	// pre_configuration.upgrade_from onto the binary under test, one at a
	// time, the new process ready before the old one stops.
	TestToolUpgradeInstance = "test_upgrade_instance"
	// TestToolApply creates or replaces Kubernetes objects: a manifest, or
	// every document of a file relative to internal/testing/. Requires mode
	// kubernetes.
	TestToolApply = "test_apply"
	// TestToolListCRs lists the objects of any kind, by namespace and
	// labels. Requires mode kubernetes.
	TestToolListCRs = "test_list_crs"
	// TestToolDeleteCR deletes an object of any kind. Requires mode
	// kubernetes.
	TestToolDeleteCR = "test_delete_cr"
)

// TestToolsHandler handles test-specific tools that operate on mock infrastructure.
// These tools are NOT exposed through the muster serve MCP server - they are
// handled directly by the test runner before delegating to the real MCP client.
type TestToolsHandler struct {
	instanceManager *musterInstanceManager
	currentInstance *MusterInstance
	mcpClient       MCPTestClient            // Default MCP client for calling tools
	userClients     map[string]MCPTestClient // Named user sessions for multi-user testing
	currentUser     string                   // Name of the currently active user ("default" if not set)
	mintedTokens    map[string]string        // Named tokens minted by test_mint_token / test_broker_token_exchange
	loginSubjects   map[string]string
	// replicaClients are the connections steps with replica: n call
	// through, by user and replica (see ClientForReplica).
	replicaClients map[string]MCPTestClient
	// principalClients are the connections steps with as_principal call
	// through, by organization and replica (see ClientForPrincipal).
	principalClients map[string]*principalClient
	debug            bool
	logger           TestLogger
}

// NewTestToolsHandler creates a new test tools handler.
func NewTestToolsHandler(instanceManager MusterInstanceManager, instance *MusterInstance, debug bool, logger TestLogger) *TestToolsHandler {
	var manager *musterInstanceManager
	if m, ok := instanceManager.(*musterInstanceManager); ok {
		manager = m
	}
	loginSubjects := make(map[string]string)
	if instance != nil {
		loginSubjects[instance.MusterOAuthAccessToken] = instance.MusterOAuthSubject
	}

	return &TestToolsHandler{
		instanceManager: manager,
		currentInstance: instance,
		userClients:     make(map[string]MCPTestClient),
		currentUser:     defaultTestUser,
		mintedTokens:    make(map[string]string),
		loginSubjects:   loginSubjects,
		debug:           debug,
		logger:          logger,
	}
}

// SetMCPClient sets the MCP client for calling tools in the muster instance.
// This is used by test_simulate_oauth_callback to call the authenticate tool.
func (h *TestToolsHandler) SetMCPClient(client MCPTestClient) {
	h.mcpClient = client
	// Also store as the "default" user for multi-user testing
	if h.userClients == nil {
		h.userClients = make(map[string]MCPTestClient)
	}
	h.userClients[defaultTestUser] = client
	h.currentUser = defaultTestUser
}

// GetCurrentClient returns the MCP client for the currently active user.
func (h *TestToolsHandler) GetCurrentClient() MCPTestClient {
	if h.currentUser != "" && h.currentUser != defaultTestUser {
		if client, exists := h.userClients[h.currentUser]; exists {
			return client
		}
	}
	return h.mcpClient
}

// GetCurrentUserName returns the name of the currently active user.
func (h *TestToolsHandler) GetCurrentUserName() string {
	if h.currentUser == "" {
		return defaultTestUser
	}
	return h.currentUser
}

// CloseAllUserClients closes all user MCP clients except the default one.
// The default client is managed by the test runner.
func (h *TestToolsHandler) CloseAllUserClients() {
	h.dropSideClients()
	for name, client := range h.userClients {
		if name != defaultTestUser && client != nil {
			if h.debug {
				h.logger.Debug("🔌 Closing MCP client for user %s\n", name)
			}
			_ = client.Close()
		}
	}
}

// HasUser returns true if a user session with the given name exists.
// This provides encapsulated access to check user existence without
// exposing the internal userClients map.
func (h *TestToolsHandler) HasUser(name string) bool {
	_, exists := h.userClients[name]
	return exists
}

// SwitchToUser switches the current user context to the specified user.
// This is used by the test runner to switch user context for as_user steps.
// Returns false if the user doesn't exist.
func (h *TestToolsHandler) SwitchToUser(name string) bool {
	client, exists := h.userClients[name]
	if !exists {
		return false
	}
	h.currentUser = name
	h.mcpClient = client
	return true
}

// testToolNames are the test helper tools the runner handles itself, never
// sent to muster serve.
var testToolNames = []string{
	TestToolSimulateOAuthCallback,
	TestToolInjectToken,
	TestToolGetOAuthServerInfo,
	TestToolForgetOAuthRegistrations,
	TestToolRestartMockOAuthServer,
	TestToolSetMockOAuthTokenOutage,
	TestToolAdvanceOAuthClock,
	TestToolReadAuthStatus,
	TestToolRevokeToken,
	TestToolCreateUser,
	TestToolSwitchUser,
	TestToolListToolsForUser,
	TestToolGetCurrentUser,
	TestToolSimulateMusterReauth,
	TestToolMusterAuthLogin,
	TestToolAddMockTool,
	TestToolRemoveMockTool,
	TestToolStopMockServer,
	TestToolStartMockServer,
	TestToolSetMockServerOutage,
	TestToolCallMetaTool,
	TestToolGetServerInfo,
	TestToolMintToken,
	TestToolBrokerTokenExchange,
	TestToolCallProtectedMCP,
	TestToolReconnectWithToken,
	TestToolScrapeMetrics,
	TestToolSetMCPServerLabels,
	TestToolResolveAuthRedirect,
	TestToolPinMCPServerAuthorizationServer,
	TestToolRestartInstance,
	TestToolStopValkey,
	TestToolStartValkey,
	TestToolSetAPIServerReachable,
	TestToolPatchCR,
	TestToolGetCR,
	TestToolQueryPostgres,
	TestToolSetPostgresReachable,
	TestToolRedeployMockServer,
	TestToolSetMockServerAuth,
	TestToolGetMockServerRejections,
	TestToolGetMockCalls,
	TestToolSetMockToolFault,
	TestToolClearMockToolFaults,
	TestToolSetMockToolResponses,
	TestToolAdvanceClock,
	TestToolWaitIdle,
	TestToolUpgradeInstance,
	TestToolApply,
	TestToolListCRs,
	TestToolDeleteCR,
	TestToolMeasureMetaTool,
	TestToolValkeyFootprint,
	TestToolDecideApproval,
	TestToolApprovalAPI,
	TestToolMCPTask,
	TestToolEvents,
	TestToolEmitMockEvents,
}

// testTools is testToolNames as a set.
var testTools = func() map[string]struct{} {
	set := make(map[string]struct{}, len(testToolNames))
	for _, name := range testToolNames {
		set[name] = struct{}{}
	}
	return set
}()

// IsTestTool returns true if the tool name is a test helper tool.
func IsTestTool(toolName string) bool {
	_, ok := testTools[toolName]
	return ok
}

// HandleTestTool executes a test helper tool and returns the result.
func (h *TestToolsHandler) HandleTestTool(ctx context.Context, toolName string, args map[string]interface{}) (interface{}, error) {
	if h.debug {
		h.logger.Debug("🧪 Handling test tool: %s with args: %v\n", toolName, args)
	}

	switch toolName {
	case TestToolSimulateOAuthCallback:
		return h.handleSimulateOAuthCallback(ctx, args)
	case TestToolInjectToken:
		return h.handleInjectToken(ctx, args)
	case TestToolGetOAuthServerInfo:
		return h.handleGetOAuthServerInfo(ctx, args)
	case TestToolForgetOAuthRegistrations:
		return h.handleForgetOAuthRegistrations(ctx, args)
	case TestToolRestartMockOAuthServer:
		return h.handleRestartMockOAuthServer(ctx, args)
	case TestToolSetMockOAuthTokenOutage:
		return h.handleSetMockOAuthTokenOutage(ctx, args)
	case TestToolAdvanceOAuthClock:
		return h.handleAdvanceOAuthClock(ctx, args)
	case TestToolReadAuthStatus:
		return h.handleReadAuthStatus(ctx, args)
	case TestToolRevokeToken:
		return h.handleRevokeToken(ctx, args)
	case TestToolCreateUser:
		return h.handleCreateUser(ctx, args)
	case TestToolSwitchUser:
		return h.handleSwitchUser(ctx, args)
	case TestToolListToolsForUser:
		return h.handleListToolsForUser(ctx, args)
	case TestToolGetCurrentUser:
		return h.handleGetCurrentUser(ctx, args)
	case TestToolSimulateMusterReauth:
		return h.handleSimulateMusterReauth(ctx, args)
	case TestToolMusterAuthLogin:
		return h.handleMusterAuthLogin(ctx, args)
	case TestToolAddMockTool:
		return h.handleAddMockTool(ctx, args)
	case TestToolRemoveMockTool:
		return h.handleRemoveMockTool(ctx, args)
	case TestToolStopMockServer:
		return h.handleStopMockServer(ctx, args)
	case TestToolStartMockServer:
		return h.handleStartMockServer(ctx, args)
	case TestToolSetMockServerOutage:
		return h.handleSetMockServerOutage(ctx, args)
	case TestToolRedeployMockServer:
		return h.handleRedeployMockServer(ctx, args)
	case TestToolSetMockServerAuth:
		return h.handleSetMockServerAuth(ctx, args)
	case TestToolGetMockServerRejections:
		return h.handleGetMockServerRejections(ctx, args)
	case TestToolGetMockCalls:
		return h.handleGetMockCalls(ctx, args)
	case TestToolSetMockToolFault:
		return h.handleSetMockToolFault(ctx, args)
	case TestToolClearMockToolFaults:
		return h.handleClearMockToolFaults(ctx, args)
	case TestToolSetMockToolResponses:
		return h.handleSetMockToolResponses(ctx, args)
	case TestToolAdvanceClock:
		return h.handleAdvanceClock(ctx, args)
	case TestToolWaitIdle:
		return h.handleWaitIdle(ctx, args)
	case TestToolUpgradeInstance:
		return h.handleUpgradeInstance(ctx, args)
	case TestToolApply:
		return h.handleApply(ctx, args)
	case TestToolListCRs:
		return h.handleListCRs(ctx, args)
	case TestToolDeleteCR:
		return h.handleDeleteCR(ctx, args)
	case TestToolCallMetaTool:
		return h.handleCallMetaTool(ctx, h.GetCurrentClient(), args)
	case TestToolMCPTask:
		return h.handleMCPTask(ctx, h.GetCurrentClient(), args)
	case TestToolScrapeMetrics:
		return h.handleScrapeMetrics(ctx, args)
	case TestToolGetServerInfo:
		return h.handleGetServerInfo(ctx, args)
	case TestToolMintToken:
		return h.handleMintToken(ctx, args)
	case TestToolBrokerTokenExchange:
		return h.handleBrokerTokenExchange(ctx, args)
	case TestToolCallProtectedMCP:
		return h.handleCallProtectedMCP(ctx, args)
	case TestToolReconnectWithToken:
		return h.handleReconnectWithToken(ctx, args)
	case TestToolSetMCPServerLabels:
		return h.handleSetMCPServerLabels(ctx, args)
	case TestToolResolveAuthRedirect:
		return h.handleResolveAuthRedirect(ctx, args)
	case TestToolPinMCPServerAuthorizationServer:
		return h.handlePinMCPServerAuthorizationServer(ctx, args)
	case TestToolRestartInstance:
		return h.handleRestartInstance(ctx, args)
	case TestToolStopValkey:
		return h.handleStopValkey(ctx, args)
	case TestToolDecideApproval:
		return h.handleDecideApproval(ctx, args)
	case TestToolApprovalAPI:
		return h.handleApprovalAPI(ctx, args)
	case TestToolStartValkey:
		return h.handleStartValkey(ctx, args)
	case TestToolSetAPIServerReachable:
		return h.handleSetAPIServerReachable(ctx, args)
	case TestToolPatchCR:
		return h.handlePatchCR(ctx, args)
	case TestToolGetCR:
		return h.handleGetCR(ctx, args)
	case TestToolQueryPostgres:
		return h.handleQueryPostgres(ctx, args)
	case TestToolSetPostgresReachable:
		return h.handleSetPostgresReachable(ctx, args)
	case TestToolMeasureMetaTool:
		return h.handleMeasureMetaTool(ctx, args)
	case TestToolValkeyFootprint:
		return h.handleValkeyFootprint(ctx, args)
	case TestToolEvents:
		return h.handleEvents(ctx, args)
	case TestToolEmitMockEvents:
		return h.handleEmitMockEvents(ctx, args)
	default:
		return nil, fmt.Errorf("unknown test tool: %s", toolName)
	}
}

// handleSetMCPServerLabels replaces metadata.labels of the named MCPServer
// definition where muster reads it -- the CR in Kubernetes mode, the file in
// the instance's config directory in filesystem mode -- while muster runs.
// Either store delivers the change as a definition update, so a scenario can
// prove that label-based toolset presets follow the live labels without a
// restart. args: server, labels.
func (h *TestToolsHandler) handleSetMCPServerLabels(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	serverName, ok := args["server"].(string)
	if !ok || serverName == "" {
		return nil, fmt.Errorf("server argument is required")
	}
	if h.instanceManager == nil || h.currentInstance == nil {
		return nil, fmt.Errorf("instance manager or current instance not available")
	}
	labels := map[string]interface{}{}
	if raw, ok := args["labels"].(map[string]interface{}); ok {
		for k, v := range raw {
			labels[k] = fmt.Sprintf("%v", v)
		}
	}

	err := h.instanceManager.MutateMCPServerDefinition(ctx, h.currentInstance, serverName, func(definition map[string]interface{}) error {
		metadata, _ := definition["metadata"].(map[string]interface{})
		if metadata == nil {
			metadata = map[string]interface{}{"name": serverName}
		}
		if len(labels) == 0 {
			delete(metadata, "labels")
		} else {
			metadata["labels"] = labels
		}
		definition["metadata"] = metadata
		return nil
	})
	if err != nil {
		return nil, err
	}
	if h.debug {
		h.logger.Debug("Set labels of MCPServer '%s' to %v\n", serverName, labels)
	}
	return map[string]interface{}{
		api.FieldSuccess: true,
		api.FieldMessage: fmt.Sprintf("Labels of MCPServer '%s' replaced", serverName),
		api.FieldServer:  serverName,
		"labels":         labels,
	}, nil
}

// handleSimulateOAuthCallback simulates a user completing the OAuth flow.
// This tool performs the complete OAuth dance:
// 1. Calls the authenticate tool for the specified server via MCP to get the auth URL
// 2. Extracts the state parameter from the auth URL (this is muster's real state)
// 3. Generates an auth code in the mock OAuth server
// 4. Calls muster's callback endpoint with the real state and auth code
// 5. Muster exchanges the code for a token and stores it internally
func (h *TestToolsHandler) handleSimulateOAuthCallback(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	serverName, ok := args["server"].(string)
	if !ok || serverName == "" {
		return nil, fmt.Errorf("server argument is required")
	}

	if h.instanceManager == nil || h.currentInstance == nil {
		return nil, fmt.Errorf("instance manager or current instance not available")
	}

	// Step 1: Call the authenticate tool via MCP to get the auth URL with real state
	// We do this FIRST because the auth URL tells us which OAuth server to use.
	//
	// A failure here is a real muster failure and must fail the step. This used
	// to fall back to injecting a token directly into the mock OAuth server,
	// which masked exactly the bug class this step exists to catch: muster
	// answering core_auth_login with "Server not found" turned into a passing
	// callback step, and the scenario failed later at the explicit
	// core_auth_login with no trace of the real cause (issue #1110).
	//
	// "auth_url" carries a challenge an earlier step obtained — the text of its
	// core_auth_login answer, through a template such as {{ .login_step }} —
	// and skips the login call: the browser leg of a flow whose server would
	// refuse to *start* one now (deactivated after the challenge, #1211).
	var authURL string
	var err error
	if given, _ := args["auth_url"].(string); given != "" {
		authURL, err = authURLFromText(given)
		if err != nil {
			return nil, fmt.Errorf("auth_url argument: %w", err)
		}
	} else {
		authURL, err = h.callAuthenticateTool(ctx, serverName)
		if err != nil {
			// SSO token reuse against a shared issuer connects during the login
			// call itself; there is no browser flow left to simulate.
			if errors.Is(err, errAlreadyConnected) {
				return map[string]interface{}{
					api.FieldSuccess: true,
					api.FieldMessage: "server already connected during core_auth_login (SSO token reuse) - no callback needed",
					api.FieldServer:  serverName,
				}, nil
			}
			return nil, fmt.Errorf("core_auth_login for %s did not return an auth URL: %w", serverName, err)
		}
	}

	if h.debug {
		h.logger.Debug("🔐 Got auth URL from authenticate tool: %s\n", authURL)
	}

	// The tool returns the muster-hosted start URL; the browser is redirected
	// from there to the upstream authorization URL. Simulate that hop to get
	// the URL carrying the OAuth parameters (client_id, PKCE, redirect_uri).
	// One browser follows the start URL and delivers the callback: muster
	// accepts a callback only from the browser that passed its sign-in check.
	browser, err := newBrowser()
	if err != nil {
		return nil, err
	}
	if strings.Contains(authURL, "/oauth/proxy/start") {
		signedInAs, err := identitySignInPersonFromArgs(args)
		if err != nil {
			return nil, err
		}
		upstreamURL, err := h.resolveStartRedirect(ctx, browser, authURL, signedInAs)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve start URL redirect: %w", err)
		}
		if h.debug {
			h.logger.Debug("🔐 Start URL resolved to upstream auth URL: %s\n", upstreamURL)
		}
		authURL = upstreamURL
	}

	// Step 2: Parse the auth URL to extract the state parameter
	parsedURL, err := url.Parse(authURL)
	if err != nil {
		return nil, fmt.Errorf("failed to parse auth URL: %w", err)
	}

	state := parsedURL.Query().Get("state")
	redirectURI := parsedURL.Query().Get("redirect_uri")
	clientID := parsedURL.Query().Get("client_id")
	scope := parsedURL.Query().Get("scope")
	codeChallenge := parsedURL.Query().Get("code_challenge")
	codeChallengeMethod := parsedURL.Query().Get("code_challenge_method")
	nonce := parsedURL.Query().Get("nonce")

	if state == "" {
		return nil, fmt.Errorf("no state parameter found in auth URL")
	}

	// Step 3: Find the OAuth server that matches the auth URL's host
	// The auth URL points to the OAuth server's authorize endpoint
	authHost := parsedURL.Scheme + "://" + parsedURL.Host

	var oauthServer *mock.OAuthServer
	var oauthServerName string
	for name, info := range h.currentInstance.MockOAuthServers {
		if strings.HasPrefix(info.IssuerURL, authHost) {
			oauthServer = h.instanceManager.GetMockOAuthServer(h.currentInstance.ID, name)
			oauthServerName = name
			break
		}
	}

	if oauthServer == nil {
		// Fall back to looking up by server ref if issuer match didn't work
		var oauthServerInfo *MockOAuthServerInfo
		oauthServerRef := h.findOAuthServerRefForMCPServer(serverName)
		if ref, exists := h.currentInstance.MockOAuthServers[oauthServerRef]; exists && ref != nil {
			oauthServerInfo = ref
			oauthServerName = ref.Name
		} else {
			// Use first available OAuth server as fallback
			for name, info := range h.currentInstance.MockOAuthServers {
				if info != nil {
					oauthServerInfo = info
					oauthServerName = name
					break
				}
			}
		}
		if oauthServerInfo != nil {
			oauthServer = h.instanceManager.GetMockOAuthServer(h.currentInstance.ID, oauthServerInfo.Name)
		}
	}

	if oauthServer == nil {
		return nil, fmt.Errorf("no mock OAuth server found for server %s (auth host: %s)", serverName, authHost)
	}

	if h.debug {
		h.logger.Debug("🔐 Simulating OAuth callback for server %s using OAuth server %s (matched via issuer %s)\n",
			serverName, oauthServerName, authHost)
		h.logger.Debug("🔐 Extracted from auth URL: state=%s..., redirect_uri=%s\n",
			state[:min(16, len(state))], redirectURI)
	}

	backendSubject, _ := args["backend_subject"].(string)
	authCode := oauthServer.GenerateAuthCodeWithSubject(clientID, redirectURI, scope, state, codeChallenge, codeChallengeMethod, backendSubject, nonce)

	if h.debug {
		h.logger.Debug("🔐 Generated auth code: %s...\n", authCode[:min(16, len(authCode))])
	}

	// Step 4: Call muster's callback endpoint with the real state and auth
	// code. Browsers and IdP redirect pages deliver this navigation more than
	// once (double redirect, prefetch); the optional "deliveries" argument
	// repeats the same callback URL to exercise muster's duplicate-delivery
	// tolerance. Every delivery must render a success outcome.
	deliveries := 1
	switch v := args["deliveries"].(type) {
	case float64:
		deliveries = int(v)
	case int:
		deliveries = v
	}
	if deliveries < 1 {
		deliveries = 1
	}

	callbackURL := fmt.Sprintf("%s?code=%s&state=%s", redirectURI, url.QueryEscape(authCode), url.QueryEscape(state))

	// RFC 9207: the `iss` parameter is absent unless a scenario asks for it.
	// "send_iss" sends the mock server's own issuer, which is what a
	// conforming authorization server returns; "iss" sends a literal value,
	// for the mismatch case.
	issParam := ""
	if literal, ok := args["iss"].(string); ok && literal != "" {
		issParam = literal
	} else if send, ok := args["send_iss"].(bool); ok && send {
		issParam = oauthServer.GetIssuerURL()
	}
	if issParam != "" {
		callbackURL += "&iss=" + url.QueryEscape(issParam)
	}

	lastStatus := 0
	for i := range deliveries {
		if h.debug {
			h.logger.Debug("🔐 Calling muster callback (delivery %d/%d): %s\n", i+1, deliveries, callbackURL)
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, callbackURL, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to create callback request: %w", err)
		}

		resp, err := browser.Do(req)
		if err != nil {
			return nil, fmt.Errorf("callback request %d failed: %w", i+1, err)
		}
		_ = resp.Body.Close()

		if h.debug {
			h.logger.Debug("🔐 Callback response status (delivery %d/%d): %d\n", i+1, deliveries, resp.StatusCode)
		}

		// Check for success (200 OK or redirect to success page)
		if resp.StatusCode < 200 || resp.StatusCode >= 400 {
			return nil, fmt.Errorf("callback delivery %d/%d returned error status: %d", i+1, deliveries, resp.StatusCode)
		}
		lastStatus = resp.StatusCode
	}

	if h.debug {
		h.logger.Debug("🔐 Callback succeeded - token stored in muster's OAuth manager\n")
	}

	// Note: The token is now stored in muster's OAuth manager.
	// The NEXT call to any protected tool (or the authenticate tool) will:
	// 1. Find the token via GetTokenByIssuer(subject, issuer)
	// 2. Use it to connect to the protected MCP server
	// 3. Make the protected tools available
	// We do NOT call authenticate a second time here - that was a workaround
	// that masked aggregator bugs and didn't match real user behavior.

	return map[string]interface{}{
		api.FieldSuccess: true,
		api.FieldMessage: "OAuth callback completed successfully - token stored",
		api.FieldServer:  serverName,
		"status_code":    lastStatus,
	}, nil
}

// resolveStartRedirect follows the muster-hosted start URL the way a browser
// would and returns the upstream authorization URL it leads to. When muster
// runs its own OAuth server, the start endpoint first sends the browser
// through the sign-in check: muster's identity provider (an auto-approving
// mock) back to muster, and from there to the start endpoint again. Those
// hops are followed; the first redirect elsewhere is the upstream one.
// signedInAs is who signs in at the check; empty means the link's owner.
func (h *TestToolsHandler) resolveStartRedirect(ctx context.Context, browser *http.Client, startURL string, signedInAs identitySignInPerson) (string, error) {
	start, err := url.Parse(startURL)
	if err != nil {
		return "", fmt.Errorf("failed to parse start URL: %w", err)
	}

	next := startURL
	for range maxSignInCheckHops {
		location, err := redirectLocation(ctx, browser, next)
		if err != nil {
			return "", err
		}
		switch {
		case sameOrigin(start, location):
			next = location
		case identitySignIn(start, location):
			subject, err := signedInAs.subjectAt(location)
			if err != nil {
				return "", err
			}
			if subject == "" {
				token := h.GetCurrentClient().AccessToken()
				subject = h.loginSubjects[token]
				if subject == "" {
					subject, err = pkgoauth.Subject(token)
					if err != nil {
						return "", fmt.Errorf("resolve test browser identity: %w", err)
					}
				}
			}
			if next, err = h.approveIdentitySignIn(location, subject); err != nil {
				return "", err
			}
		default:
			return location, nil
		}
	}
	return "", fmt.Errorf("start URL did not lead to an upstream authorization URL within %d redirects", maxSignInCheckHops)
}

// maxSignInCheckHops bounds the redirects resolveStartRedirect follows: the
// start endpoint, muster's identity provider, muster's OAuth callback and the
// start endpoint again.
const maxSignInCheckHops = 5

// sameOrigin reports whether location is on the start URL's origin: muster
// itself, its OAuth server's callback or the start endpoint again.
func sameOrigin(start *url.URL, location string) bool {
	parsed, err := url.Parse(location)
	return err == nil && parsed.Scheme == start.Scheme && parsed.Host == start.Host
}

// identitySignIn reports whether location is the sign-in check's request to
// muster's identity provider: an authorization URL whose redirect_uri is
// muster's OAuth server callback.
func identitySignIn(start *url.URL, location string) bool {
	parsed, err := url.Parse(location)
	if err != nil {
		return false
	}
	redirectURI, err := url.Parse(parsed.Query().Get("redirect_uri"))
	return err == nil && redirectURI.Host == start.Host && redirectURI.Path == "/oauth/callback"
}

// approveIdentitySignIn plays muster's identity provider approving the
// sign-in check for subject, the person in the browser, and returns where the
// provider sends the browser: muster's OAuth server callback with the code.
func (h *TestToolsHandler) approveIdentitySignIn(location, subject string) (string, error) {
	signIn, err := url.Parse(location)
	if err != nil {
		return "", fmt.Errorf("failed to parse sign-in check URL: %w", err)
	}
	issuer := signIn.Scheme + "://" + signIn.Host
	for name, info := range h.currentInstance.MockOAuthServers {
		if info == nil || !strings.HasPrefix(info.IssuerURL, issuer) {
			continue
		}
		idp := h.instanceManager.GetMockOAuthServer(h.currentInstance.ID, name)
		if idp == nil {
			break
		}
		q := signIn.Query()
		code := idp.GenerateAuthCodeWithSubject(q.Get("client_id"), q.Get("redirect_uri"), q.Get("scope"), q.Get("state"),
			q.Get("code_challenge"), q.Get("code_challenge_method"), subject, q.Get("nonce"))
		callback, err := url.Parse(q.Get("redirect_uri"))
		if err != nil {
			return "", fmt.Errorf("failed to parse sign-in check redirect_uri: %w", err)
		}
		cq := callback.Query()
		cq.Set("code", code)
		cq.Set("state", q.Get("state"))
		callback.RawQuery = cq.Encode()
		return callback.String(), nil
	}
	return "", fmt.Errorf("no mock OAuth server serves muster's identity provider at %s", issuer)
}

// newBrowser returns a client that keeps cookies like a browser and does not
// follow redirects, so each hop can be inspected.
func newBrowser() (*http.Client, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create cookie jar: %w", err)
	}
	return &http.Client{
		Timeout: 30 * time.Second,
		Jar:     jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}

// redirectLocation requests target and returns the Location of its redirect.
func redirectLocation(ctx context.Context, client *http.Client, target string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return "", fmt.Errorf("failed to create request for %s: %w", target, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("request to %s failed: %w", target, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 300 || resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", fmt.Errorf("%s returned status %d instead of a redirect: %s", target, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	location := resp.Header.Get("Location")
	if location == "" {
		return "", fmt.Errorf("%s redirect has no Location header", target)
	}
	return location, nil
}

// errAlreadyConnected reports that core_auth_login connected (or found the
// server already authenticated) without needing a browser flow — e.g. SSO
// token reuse against a shared issuer. There is no auth URL to follow, and
// nothing left for the callback simulation to do.
var errAlreadyConnected = errors.New("server is already connected, no auth URL issued")

// callAuthenticateTool calls the core_auth_login tool via MCP to get the auth URL.
// Returns errAlreadyConnected when the login succeeded without a browser flow.
func (h *TestToolsHandler) callAuthenticateTool(ctx context.Context, serverName string) (string, error) {
	if h.mcpClient == nil {
		return "", fmt.Errorf("MCP client not available")
	}

	// Use the unified core_auth_login tool with server argument
	authToolName := "core_auth_login"

	if h.debug {
		h.logger.Debug("🔐 Calling authenticate tool: %s with server=%s\n", authToolName, serverName)
	}

	result, err := h.mcpClient.CallTool(ctx, authToolName, map[string]interface{}{
		api.FieldServer: serverName,
	})
	if err != nil {
		return "", fmt.Errorf("authenticate tool call failed: %w", err)
	}

	// Extract the auth URL from the result
	authURL, err := h.extractAuthURLFromResult(result)
	if err != nil {
		if text, textErr := extractTextFromResult(result); textErr == nil &&
			(strings.Contains(text, api.AuthMsgSuccessfullyConnected) || strings.Contains(text, "already authenticated")) {
			return "", errAlreadyConnected
		}
		return "", err
	}
	return authURL, nil
}

// extractAuthURLFromResult extracts the authorization URL from an MCP tool result.
func (h *TestToolsHandler) extractAuthURLFromResult(result interface{}) (string, error) {
	// The result is an MCP CallToolResult with Content array
	// We need to extract the text content and find the auth URL
	text, err := extractTextFromResult(result)
	if err != nil {
		return "", err
	}
	return authURLFromText(text)
}

// authURLFromText finds the authorization URL in the text of a core_auth_login
// answer: a JSON auth_url/authorization_url field, or the first URL in prose.
func authURLFromText(text string) (string, error) {
	// The text might be JSON with an auth_url field, or contain a URL directly
	// Try to parse as JSON first
	var authResponse map[string]interface{}
	if err := json.Unmarshal([]byte(text), &authResponse); err == nil {
		if authURL, ok := authResponse["auth_url"].(string); ok {
			return authURL, nil
		}
		if authURL, ok := authResponse["authorization_url"].(string); ok {
			return authURL, nil
		}
	}

	// Look for URL in the text
	if strings.Contains(text, "http") {
		// Find URL patterns in the text
		// A stored structured result renders as a Go map, where the URL
		// follows its key (auth_url:https://...).
		for _, word := range strings.Fields(text) {
			if i := strings.Index(word, "http://"); i >= 0 {
				word = word[i:]
			} else if i := strings.Index(word, "https://"); i >= 0 {
				word = word[i:]
			} else {
				continue
			}
			// Clean up any trailing punctuation
			return strings.TrimRight(word, ".,;:)]"), nil
		}
	}

	return "", fmt.Errorf("could not find auth URL in result: %s", text)
}

// extractTextFromResult returns the first text content block of an MCP tool
// result.
func extractTextFromResult(result interface{}) (string, error) {
	resultBytes, err := json.Marshal(result)
	if err != nil {
		return "", fmt.Errorf("failed to marshal result: %w", err)
	}

	var resultMap map[string]interface{}
	if err := json.Unmarshal(resultBytes, &resultMap); err != nil {
		return "", fmt.Errorf("failed to unmarshal result: %w", err)
	}

	content, ok := resultMap["content"].([]interface{})
	if !ok || len(content) == 0 {
		return "", fmt.Errorf("no content in result")
	}

	contentItem, ok := content[0].(map[string]interface{})
	if !ok {
		return "", fmt.Errorf("invalid content item format")
	}

	text, ok := contentItem["text"].(string)
	if !ok {
		return "", fmt.Errorf("no text field in content")
	}

	return text, nil
}

// handleInjectToken directly injects an access token for a server.
// This is useful for testing authenticated tool calls without going through the full OAuth flow.
func (h *TestToolsHandler) handleInjectToken(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	serverName, ok := args["server"].(string)
	if !ok || serverName == "" {
		return nil, fmt.Errorf("server argument is required")
	}

	token, ok := args["token"].(string)
	if !ok || token == "" {
		return nil, fmt.Errorf("token argument is required")
	}

	if h.instanceManager == nil || h.currentInstance == nil {
		return nil, fmt.Errorf("instance manager or current instance not available")
	}

	// Find the OAuth server for this MCP server
	oauthServerRef := h.findOAuthServerRefForMCPServer(serverName)
	if oauthServerRef == "" {
		// Try to use any available OAuth server
		for name := range h.currentInstance.MockOAuthServers {
			oauthServerRef = name
			break
		}
	}

	if oauthServerRef == "" {
		return nil, fmt.Errorf("no OAuth server found for server %s", serverName)
	}

	oauthServer := h.instanceManager.GetMockOAuthServer(h.currentInstance.ID, oauthServerRef)
	if oauthServer == nil {
		return nil, fmt.Errorf("mock OAuth server %s not running", oauthServerRef)
	}

	// Add the token directly to the OAuth server's token store
	scope := "openid profile"
	if s, ok := args["scope"].(string); ok {
		scope = s
	}

	expiresIn := 3600 // 1 hour default
	if e, ok := args["expires_in"].(float64); ok {
		expiresIn = int(e)
	}

	expiresAt := time.Now().Add(time.Duration(expiresIn) * time.Second)
	refreshToken := fmt.Sprintf("refresh-%s", token)

	oauthServer.AddToken(token, refreshToken, scope, oauthServer.GetClientID(), expiresAt)

	if h.debug {
		h.logger.Debug("🔐 Injected token for server %s: %s...\n", serverName, token[:min(16, len(token))])
	}

	return map[string]interface{}{
		api.FieldSuccess: true,
		api.FieldMessage: fmt.Sprintf("Token injected successfully for server %s", serverName),
		api.FieldServer:  serverName,
	}, nil
}

// handleGetOAuthServerInfo returns information about a mock OAuth server.
func (h *TestToolsHandler) handleGetOAuthServerInfo(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	serverName, ok := args["server"].(string)
	if !ok || serverName == "" {
		// Return info about all OAuth servers
		if h.currentInstance == nil {
			return nil, fmt.Errorf("current instance not available")
		}

		servers := make(map[string]interface{})
		for name, info := range h.currentInstance.MockOAuthServers {
			servers[name] = map[string]interface{}{
				api.FieldName: info.Name,
				"port":        info.Port,
				"issuer_url":  info.IssuerURL,
				"profile":     info.Profile,
			}
		}

		return map[string]interface{}{
			"oauth_servers": servers,
		}, nil
	}

	// Return info about specific OAuth server
	info, exists := h.currentInstance.MockOAuthServers[serverName]
	if !exists {
		return nil, fmt.Errorf("OAuth server %s not found", serverName)
	}

	result := map[string]interface{}{
		api.FieldName: info.Name,
		"port":        info.Port,
		"issuer_url":  info.IssuerURL,
		"profile":     info.Profile,
	}

	// Live DCR state, so scenarios can assert whether (and how often)
	// muster registered itself via RFC 7591.
	if h.instanceManager != nil {
		if server := h.instanceManager.GetMockOAuthServer(h.currentInstance.ID, serverName); server != nil {
			result["dcr_registrations"] = server.RegistrationCount()
			result["dcr_registered_clients"] = server.RegisteredClientCount()
		}
	}

	return result, nil
}

// handleAdvanceOAuthClock advances the mock OAuth server's clock for testing token expiry.
// This allows tests to simulate token expiry without waiting for real time to pass.
func (h *TestToolsHandler) handleAdvanceOAuthClock(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	duration, ok := args["duration"].(string)
	if !ok || duration == "" {
		return nil, fmt.Errorf("duration argument required (e.g., '5m', '1h')")
	}

	d, err := time.ParseDuration(duration)
	if err != nil {
		return nil, fmt.Errorf("invalid duration: %w", err)
	}

	if h.instanceManager == nil || h.currentInstance == nil {
		return nil, fmt.Errorf("instance manager or current instance not available")
	}

	// Get optional server name - if provided, only advance that server's clock
	serverName, _ := args["server"].(string)

	advancedServers := []string{}

	if serverName != "" {
		// Advance specific OAuth server's clock
		oauthServer := h.instanceManager.GetMockOAuthServer(h.currentInstance.ID, serverName)
		if oauthServer == nil {
			return nil, fmt.Errorf("OAuth server %s not found", serverName)
		}
		if mockClock, ok := oauthServer.GetClock().(mock.Advancer); ok {
			mockClock.Advance(d)
			advancedServers = append(advancedServers, serverName)
			if h.debug {
				h.logger.Debug("🕐 Advanced OAuth clock for %s by %s\n", serverName, duration)
			}
		} else {
			return nil, fmt.Errorf("OAuth server %s does not use a mock clock", serverName)
		}
	} else {
		// Advance all OAuth servers' clocks
		for name := range h.currentInstance.MockOAuthServers {
			oauthServer := h.instanceManager.GetMockOAuthServer(h.currentInstance.ID, name)
			if oauthServer != nil {
				if mockClock, ok := oauthServer.GetClock().(mock.Advancer); ok {
					mockClock.Advance(d)
					advancedServers = append(advancedServers, name)
					if h.debug {
						h.logger.Debug("🕐 Advanced OAuth clock for %s by %s\n", name, duration)
					}
				}
			}
		}
	}

	if len(advancedServers) == 0 {
		return nil, fmt.Errorf("no OAuth servers with mock clocks found")
	}

	return map[string]interface{}{
		api.FieldSuccess:   true,
		api.FieldMessage:   fmt.Sprintf("Advanced OAuth clock by %s", duration),
		"advanced_by":      d.String(),
		"servers_advanced": advancedServers,
	}, nil
}

// handleRevokeToken revokes all tokens on the mock OAuth server.
// This simulates server-side token revocation while the client still has the token cached.
//
// Args:
//   - server (optional): Name of a specific OAuth server. If not provided, revokes on all servers.
//
// Returns success status and the number of tokens revoked.
func (h *TestToolsHandler) handleRevokeToken(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	if h.instanceManager == nil || h.currentInstance == nil {
		return nil, fmt.Errorf("instance manager or current instance not available")
	}

	// Get optional server name
	serverName, _ := args["server"].(string)

	revokedServers := []string{}
	totalRevoked := 0

	if serverName != "" {
		// Revoke on specific OAuth server
		oauthServer := h.instanceManager.GetMockOAuthServer(h.currentInstance.ID, serverName)
		if oauthServer == nil {
			return nil, fmt.Errorf("OAuth server %s not found", serverName)
		}
		count := oauthServer.RevokeAllTokens()
		totalRevoked += count
		revokedServers = append(revokedServers, serverName)
		if h.debug {
			h.logger.Debug("🔐 Revoked all tokens (%d) on OAuth server %s\n", count, serverName)
		}
	} else {
		// Revoke on all OAuth servers
		for name := range h.currentInstance.MockOAuthServers {
			oauthServer := h.instanceManager.GetMockOAuthServer(h.currentInstance.ID, name)
			if oauthServer != nil {
				count := oauthServer.RevokeAllTokens()
				totalRevoked += count
				revokedServers = append(revokedServers, name)
				if h.debug {
					h.logger.Debug("🔐 Revoked all tokens (%d) on OAuth server %s\n", count, name)
				}
			}
		}
	}

	if len(revokedServers) == 0 {
		return nil, fmt.Errorf("no OAuth servers found to revoke tokens on")
	}

	return map[string]interface{}{
		api.FieldSuccess:  true,
		api.FieldMessage:  fmt.Sprintf("Revoked %d tokens on %d OAuth server(s)", totalRevoked, len(revokedServers)),
		"tokens_revoked":  totalRevoked,
		"servers_updated": revokedServers,
	}, nil
}

// findOAuthServerRefForMCPServer finds the OAuth server reference for an MCP server.
// This looks up the MCP server configuration to find which OAuth server it uses.
//
// Currently returns empty string as the MCP server -> OAuth server mapping isn't
// stored with the running instance. The caller falls back to using the first
// available OAuth server when empty is returned. This works for most test scenarios
// which use a single OAuth server.
//
// Future enhancement: Store the oauth.mock_oauth_server_ref configuration with
// the MockHTTPServerInfo to enable proper mapping when multiple OAuth servers exist.
func (h *TestToolsHandler) findOAuthServerRefForMCPServer(_ string) string {
	return ""
}

// TestToolResult wraps a result from a test tool to match MCP response format.
type TestToolResult struct {
	Content []TestToolContent `json:"content"`
	IsError bool              `json:"isError,omitempty"`
}

// TestToolContent represents content in a test tool result.
type TestToolContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// WrapTestToolResult wraps a test tool result in MCP-compatible format.
func WrapTestToolResult(result interface{}, err error) *TestToolResult {
	if err != nil {
		return &TestToolResult{
			Content: []TestToolContent{
				{Type: "text", Text: err.Error()},
			},
			IsError: true,
		}
	}

	// Marshal the result to JSON
	jsonBytes, jsonErr := json.Marshal(result)
	if jsonErr != nil {
		return &TestToolResult{
			Content: []TestToolContent{
				{Type: "text", Text: fmt.Sprintf("failed to marshal result: %v", jsonErr)},
			},
			IsError: true,
		}
	}

	return &TestToolResult{
		Content: []TestToolContent{
			{Type: "text", Text: string(jsonBytes)},
		},
		IsError: false,
	}
}

// handleReadAuthStatus reads the auth://status resource to verify authentication state.
// This tool reads the auth://status MCP resource and returns the authentication status
// of all MCP servers. It can optionally filter by server name.
//
// Args:
//   - server (optional): Name of a specific server to check status for
//
// Returns the auth status as JSON, including:
//   - Server names and their connection status ("connected", "auth_required", etc.)
//   - SSO mechanism info (token_forwarding_enabled, token_exchange_enabled)
func (h *TestToolsHandler) handleReadAuthStatus(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	if h.mcpClient == nil {
		return nil, fmt.Errorf("MCP client not available for reading auth status")
	}

	// Read the auth://status resource
	result, err := h.mcpClient.ReadResource(ctx, "auth://status")
	if err != nil {
		return &TestToolResult{
			Content: []TestToolContent{
				{Type: "text", Text: fmt.Sprintf("failed to read auth://status: %v", err)},
			},
			IsError: true,
		}, nil
	}

	// Extract the text content from the resource result
	if result == nil || len(result.Contents) == 0 {
		return &TestToolResult{
			Content: []TestToolContent{
				{Type: "text", Text: "auth://status resource returned empty content"},
			},
			IsError: true,
		}, nil
	}

	// Get the text content - the auth status is returned as JSON
	var statusJSON string
	for _, content := range result.Contents {
		// Use the mcp helper to extract text content
		if textContent, ok := mcp.AsTextResourceContents(content); ok {
			statusJSON = textContent.Text
			break
		}
	}

	if statusJSON == "" {
		return &TestToolResult{
			Content: []TestToolContent{
				{Type: "text", Text: "could not extract text from auth://status resource"},
			},
			IsError: true,
		}, nil
	}

	// If a specific server was requested, filter the response
	if serverName, ok := args["server"].(string); ok && serverName != "" {
		// Parse the JSON using the shared type from pkg/oauth
		var authStatus pkgoauth.AuthStatusResponse
		if err := json.Unmarshal([]byte(statusJSON), &authStatus); err != nil {
			return &TestToolResult{
				Content: []TestToolContent{
					{Type: "text", Text: fmt.Sprintf("failed to parse auth status: %v", err)},
				},
				IsError: true,
			}, nil
		}

		// Find the specific server
		for _, srv := range authStatus.Servers {
			if srv.Name == serverName {
				filtered, _ := json.MarshalIndent(srv, "", "  ")
				return &TestToolResult{
					Content: []TestToolContent{
						{Type: "text", Text: string(filtered)},
					},
					IsError: false,
				}, nil
			}
		}

		return &TestToolResult{
			Content: []TestToolContent{
				{Type: "text", Text: fmt.Sprintf("server '%s' not found in auth status", serverName)},
			},
			IsError: true,
		}, nil
	}

	// Return the full auth status
	return &TestToolResult{
		Content: []TestToolContent{
			{Type: "text", Text: statusJSON},
		},
		IsError: false,
	}, nil
}

// handleCreateUser creates a new user session for multi-user testing.
// This tool creates a new MCP client connection with a separate session ID,
// simulating a different user connecting to the same muster instance.
//
// Args:
//   - name: Required. Name for this user session (e.g., "user-a", "alice").
//
// Returns success status with the user name.
func (h *TestToolsHandler) handleCreateUser(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	userName, ok := args["name"].(string)
	if !ok || userName == "" {
		return nil, fmt.Errorf("name argument is required")
	}

	// Check if user already exists
	if _, exists := h.userClients[userName]; exists {
		return nil, fmt.Errorf("user '%s' already exists", userName)
	}

	if h.currentInstance == nil {
		return nil, fmt.Errorf("current instance not available")
	}

	if h.debug {
		h.logger.Debug("👤 Creating new user session: %s\n", userName)
	}

	// Create a new MCP client for this user
	newClient := NewMCPTestClientWithLogger(h.debug, h.logger)

	// Connect with optional OAuth token if muster OAuth is enabled
	var connectErr error
	if h.currentInstance.MusterOAuthAccessToken != "" {
		connectErr = newClient.ConnectWithAuth(ctx, h.currentInstance.Endpoint, h.currentInstance.MusterOAuthAccessToken)
	} else {
		connectErr = newClient.Connect(ctx, h.currentInstance.Endpoint)
	}

	if connectErr != nil {
		return nil, fmt.Errorf("failed to create user session '%s': %w", userName, connectErr)
	}

	// Store the new client
	h.userClients[userName] = newClient

	if h.debug {
		h.logger.Debug("✅ Created user session: %s (now have %d user sessions)\n", userName, len(h.userClients))
	}

	return map[string]interface{}{
		api.FieldSuccess: true,
		api.FieldMessage: fmt.Sprintf("Created user session '%s'", userName),
		"user":           userName,
		"total_users":    len(h.userClients),
		"current_user":   h.currentUser,
	}, nil
}

// handleSwitchUser switches to a different user session.
// After switching, all subsequent tool calls will use this user's MCP client.
//
// Args:
//   - name: Required. Name of the user session to switch to.
//
// Returns success status with the new current user.
func (h *TestToolsHandler) handleSwitchUser(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	userName, ok := args["name"].(string)
	if !ok || userName == "" {
		return nil, fmt.Errorf("name argument is required")
	}

	// Check if user exists
	if _, exists := h.userClients[userName]; !exists {
		available := make([]string, 0, len(h.userClients))
		for name := range h.userClients {
			available = append(available, name)
		}
		return nil, fmt.Errorf("user '%s' not found; available users: %v", userName, available)
	}

	previousUser := h.currentUser
	h.currentUser = userName
	h.mcpClient = h.userClients[userName]

	if h.debug {
		h.logger.Debug("👤 Switched from user '%s' to user '%s'\n", previousUser, userName)
	}

	return map[string]interface{}{
		api.FieldSuccess: true,
		api.FieldMessage: fmt.Sprintf("Switched to user '%s'", userName),
		"current_user":   userName,
		"previous_user":  previousUser,
	}, nil
}

// handleListToolsForUser lists tools visible to a specific user.
// This allows verifying that different users see different tools
// based on their OAuth authentication state.
//
// Args:
//   - name: Optional. Name of the user session to list tools for.
//     If not provided, lists tools for the current user.
//
// Returns the list of tool names visible to the specified user.
func (h *TestToolsHandler) handleListToolsForUser(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	userName := h.currentUser
	if name, ok := args["name"].(string); ok && name != "" {
		userName = name
	}

	client, exists := h.userClients[userName]
	if !exists {
		return nil, fmt.Errorf("user '%s' not found", userName)
	}

	if h.debug {
		h.logger.Debug("Listing tools for user '%s' via list_tools meta-tool\n", userName)
	}

	// Page through the list_tools meta-tool directly (not through the
	// call_tool wrapper). MCP tools/list only returns meta-tools; downstream
	// tools are discovered via list_tools.
	toolNames, err := listToolNames(ctx, client)
	if err != nil {
		return nil, fmt.Errorf("failed to list tools for user '%s': %w", userName, err)
	}

	if h.debug {
		h.logger.Debug("User '%s' has %d tools\n", userName, len(toolNames))
	}

	return map[string]interface{}{
		api.FieldSuccess: true,
		"user":           userName,
		"tool_count":     len(toolNames),
		api.FieldTools:   toolNames,
	}, nil
}

// listToolNames pages through the list_tools meta-tool on the given client and
// returns the names of every tool the session can see.
func listToolNames(ctx context.Context, client MCPTestClient) ([]string, error) {
	response, err := metatools.ListAllTools(ctx, client.CallToolDirect)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(response.Tools))
	for _, t := range response.Tools {
		names = append(names, t.Name)
	}
	return names, nil
}

// handleGetCurrentUser returns the name of the currently active user.
func (h *TestToolsHandler) handleGetCurrentUser(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	available := make([]string, 0, len(h.userClients))
	for name := range h.userClients {
		available = append(available, name)
	}

	return map[string]interface{}{
		api.FieldSuccess:  true,
		"current_user":    h.currentUser,
		"available_users": available,
		"total_users":     len(h.userClients),
	}, nil
}

// handleGetServerInfo reports the protocol version and capabilities the
// aggregator returned in the initialize response for the active session.
func (h *TestToolsHandler) handleGetServerInfo(_ context.Context, _ map[string]interface{}) (interface{}, error) {
	client := h.GetCurrentClient()
	if client == nil {
		return nil, fmt.Errorf("no MCP client available for user %q", h.currentUser)
	}

	initResult := client.InitializeResult()
	if initResult == nil {
		return nil, fmt.Errorf("MCP client for user %q has no initialize result", h.currentUser)
	}

	result := map[string]interface{}{
		api.FieldSuccess:   true,
		"protocol_version": initResult.ProtocolVersion,
		"server_name":      initResult.ServerInfo.Name,
		"has_tools":        initResult.Capabilities.Tools != nil,
		"has_prompts":      initResult.Capabilities.Prompts != nil,
		"has_resources":    initResult.Capabilities.Resources != nil,
	}
	if resources := initResult.Capabilities.Resources; resources != nil {
		result["resources_subscribe"] = resources.Subscribe
		result["resources_list_changed"] = resources.ListChanged
	}
	if extensions := initResult.Capabilities.Extensions; len(extensions) > 0 {
		result["extensions"] = extensions
	}

	return result, nil
}

// handleScrapeMetrics fetches the instance's Prometheus /metrics endpoint and
// returns the exposition text, optionally narrowed to lines containing the
// "filter" substring.
//
// This is the seam that lets a scenario assert on metrics end to end: the
// scrape goes through the real OTel Prometheus exporter in the real muster
// serve process, so it catches naming and label translation that a Go test
// against an in-memory reader cannot (dots becoming underscores, _total
// suffixes, attribute-to-label mapping).
//
// A newly reconciled state can take a moment to reach the exporter, so
// scenarios pair this with expected.wait_for_state on the step, which
// re-invokes the scrape until the expectations hold.
func (h *TestToolsHandler) handleScrapeMetrics(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	if h.currentInstance == nil {
		return nil, fmt.Errorf("no muster instance available to scrape")
	}
	target, err := h.replicaTarget(args)
	if err != nil {
		return nil, err
	}
	if target.MetricsPort == 0 {
		return nil, fmt.Errorf("muster instance %s has no metrics port", target.ID)
	}

	filter, _ := args["filter"].(string)
	endpoint := fmt.Sprintf("http://127.0.0.1:%d/metrics", target.MetricsPort)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("build metrics request: %w", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("scrape %s: %w", endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read metrics response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("scrape %s returned %d", endpoint, resp.StatusCode)
	}

	// Comments (# HELP / # TYPE) are dropped: a scenario asserting on a metric
	// name would otherwise match its own HELP line and pass without the metric
	// ever being exported.
	var matched []string
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if filter != "" && !strings.Contains(line, filter) {
			continue
		}
		matched = append(matched, line)
	}

	return map[string]interface{}{
		api.FieldSuccess: true,
		"endpoint":       endpoint,
		"filter":         filter,
		"line_count":     len(matched),
		"metrics":        matched,
	}, nil
}

// handleSimulateMusterReauth simulates re-authentication to muster with a new token.
// This is used to test the token refresh + SSO reconnection flow.
//
// The key behavior being tested:
// - After re-auth, the user can re-establish connections to SSO servers
// - This tests the token refresh and SSO reconnection paths
//
// This tool:
// 1. Refreshes the muster access token via the refresh token
// 2. Closes the old MCP client and creates a new one with the new token
// 3. The user can then use core_auth_login to re-authenticate to SSO servers
func (h *TestToolsHandler) handleSimulateMusterReauth(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	if h.mcpClient == nil {
		return nil, fmt.Errorf("MCP client not available")
	}

	if h.currentInstance == nil || h.instanceManager == nil {
		return nil, fmt.Errorf("instance manager or current instance not available")
	}

	// Step 1: Use the refresh token from the initial login to get a new access token.
	// This avoids re-registering a client and hitting rate limits.
	if h.currentInstance.MusterOAuthRefreshToken == "" || h.currentInstance.MusterOAuthClientID == "" {
		return nil, fmt.Errorf("no refresh token or client ID from initial login (run test_muster_auth_login first)")
	}

	baseURL := pkgoauth.NormalizeServerURL(h.currentInstance.Endpoint)

	tokenValues := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {h.currentInstance.MusterOAuthRefreshToken},
		"client_id":     {h.currentInstance.MusterOAuthClientID},
		"resource":      {baseURL},
	}
	if forged, _ := args["forged_assertion"].(bool); forged {
		key, err := newAssertionKey()
		if err != nil {
			return nil, err
		}
		if err := addClientAssertion(tokenValues, key, h.currentInstance.MusterOAuthClientID, baseURL); err != nil {
			return nil, err
		}
		return checkForgedClientAssertion(ctx, baseURL+"/oauth/token", tokenValues)
	}
	if err := addClientAssertion(tokenValues, h.currentInstance.MusterOAuthAssertionKey, h.currentInstance.MusterOAuthClientID, baseURL); err != nil {
		return nil, err
	}
	tokenResult, err := exchangeOAuthToken(ctx, baseURL+"/oauth/token", tokenValues)
	if err != nil {
		return nil, fmt.Errorf("token refresh failed: %w", err)
	}

	h.loginSubjects[tokenResult.AccessToken] = h.loginSubjects[h.currentInstance.MusterOAuthAccessToken]
	h.currentInstance.MusterOAuthAccessToken = tokenResult.AccessToken
	if tokenResult.RefreshToken != "" {
		h.currentInstance.MusterOAuthRefreshToken = tokenResult.RefreshToken
	}

	if h.debug {
		h.logger.Debug("🔄 Obtained new muster access token via refresh token\n")
	}

	// Step 2: Close the old client and reconnect with the new token.
	// User identity is derived from the OAuth subject claim, so a fresh
	// connection with the new token is sufficient.
	if err := h.mcpClient.Close(); err != nil {
		h.logger.Error("warning: failed to close existing MCP client: %v\n", err)
	}

	if err := h.mcpClient.ConnectWithAuth(ctx, h.currentInstance.Endpoint, tokenResult.AccessToken); err != nil {
		return nil, fmt.Errorf("failed to reconnect MCP client with new token: %w", err)
	}

	if h.debug {
		h.logger.Debug("✅ Muster re-auth complete: closed old client and reconnected with new token\n")
	}

	return map[string]interface{}{
		api.FieldSuccess: true,
		api.FieldMessage: "Successfully re-authenticated to muster with new token",
	}, nil
}

// oauthTokenResult holds the tokens returned by an OAuth token endpoint.
type oauthTokenResult struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
}

// exchangeOAuthToken POSTs form data to the given token URL and decodes the
// access/refresh token response. It is shared between handleMusterAuthLogin
// (authorization_code grant) and handleSimulateMusterReauth (refresh_token grant).
func exchangeOAuthToken(ctx context.Context, tokenURL string, data url.Values) (*oauthTokenResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(data.Encode()))
	if err != nil {
		return nil, fmt.Errorf("failed to create token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("token request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("token request failed (status %d): %s", resp.StatusCode, string(body))
	}

	var result oauthTokenResult
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("failed to decode token response: %w", err)
	}

	if result.AccessToken == "" {
		return nil, fmt.Errorf("no access_token in token response")
	}

	return &result, nil
}

// handleMusterAuthLogin simulates `muster auth login` by completing the OAuth
// callback to muster itself. This stores the ID token in muster's token store,
// which is required for SSO token forwarding to work.
//
// This tool:
// 1. Finds the mock OAuth server configured as muster's OAuth server (use_as_muster_oauth_server: true)
// 2. Calls muster's /oauth/authorize to start the OAuth flow and get redirected to Dex
// 3. Generates an auth code on the mock Dex server
// 4. Calls muster's /oauth/callback endpoint with the auth code
// 5. Muster exchanges the code with Dex and stores the token
//
// After this, SSO token forwarding will work because the ID token is available.
func (h *TestToolsHandler) handleMusterAuthLogin(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	if h.currentInstance == nil || h.instanceManager == nil {
		return nil, fmt.Errorf("instance manager or current instance not available")
	}

	// Find the mock OAuth server configured as muster's OAuth server
	var musterOAuthServerName string
	var musterOAuthServerInfo *MockOAuthServerInfo
	for name, info := range h.currentInstance.MockOAuthServers {
		if info.UseAsMusterOAuthServer {
			musterOAuthServerName = name
			musterOAuthServerInfo = info
			break
		}
	}

	if musterOAuthServerInfo == nil {
		return nil, fmt.Errorf("no muster OAuth server found (need a mock OAuth server with use_as_muster_oauth_server: true)")
	}

	musterOAuthServer := h.instanceManager.GetMockOAuthServer(h.currentInstance.ID, musterOAuthServerName)
	if musterOAuthServer == nil {
		return nil, fmt.Errorf("mock OAuth server %s not running", musterOAuthServerName)
	}

	if h.debug {
		h.logger.Debug("🔐 Simulating muster auth login using OAuth server %s (issuer: %s)\n",
			musterOAuthServerName, musterOAuthServerInfo.IssuerURL)
	}

	baseURL := pkgoauth.NormalizeServerURL(h.currentInstance.Endpoint)

	// Get the client ID from the mock OAuth server config - this is the client muster uses to talk to Dex
	dexClientID := musterOAuthServer.GetClientID()

	// Client ID and redirect URI for muster's OAuth server
	musterClientID := baseURL + "/.well-known/oauth-client.json" // Self-hosted CIMD client ID
	musterRedirectURI := baseURL + "/oauth/callback"

	// Use all accepted scopes from the mock OAuth server to ensure downstream MCP servers
	// can validate tokens with their required scopes (e.g., mcp:admin)
	scopes := musterOAuthServer.GetScopes()
	scope := strings.Join(scopes, " ")

	// Step 0: Register the client with muster's OAuth server via Dynamic Client Registration
	// This is required before we can start the authorization flow
	registerURL := baseURL + "/oauth/register"
	registerPayload := map[string]interface{}{
		"client_name":                "muster-test-client",
		"redirect_uris":              []string{musterRedirectURI},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none", // Public client
		"application_type":           "web",
		"client_uri":                 musterClientID,
	}

	var assertionKey *ecdsa.PrivateKey
	if method, _ := args["token_endpoint_auth_method"].(string); method == "private_key_jwt" {
		var err error
		assertionKey, err = newAssertionKey()
		if err != nil {
			return nil, err
		}
		registerPayload["token_endpoint_auth_method"] = method
		registerPayload["token_endpoint_auth_signing_alg"] = "ES256"
		registerPayload["jwks"] = jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &assertionKey.PublicKey, KeyID: "bdd-key", Algorithm: "ES256", Use: "sig"}}}
	}
	registerBody, err := json.Marshal(registerPayload)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal registration payload: %w", err)
	}

	registerReq, err := http.NewRequestWithContext(ctx, http.MethodPost, registerURL, strings.NewReader(string(registerBody)))
	if err != nil {
		return nil, fmt.Errorf("failed to create registration request: %w", err)
	}
	registerReq.Header.Set("Content-Type", "application/json")

	registerClient := &http.Client{Timeout: 30 * time.Second}
	registerResp, err := registerClient.Do(registerReq)
	if err != nil {
		return nil, fmt.Errorf("client registration request failed: %w", err)
	}
	defer func() { _ = registerResp.Body.Close() }()

	if registerResp.StatusCode != http.StatusCreated && registerResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(registerResp.Body, 4096))
		return nil, fmt.Errorf("client registration failed (status %d): %s", registerResp.StatusCode, string(body))
	}

	var registrationResult struct {
		ClientID string `json:"client_id"`
	}
	if err := json.NewDecoder(registerResp.Body).Decode(&registrationResult); err != nil {
		return nil, fmt.Errorf("failed to decode registration response: %w", err)
	}

	// Use the registered client ID (muster may assign its own)
	registeredClientID := registrationResult.ClientID
	if registeredClientID == "" {
		registeredClientID = musterClientID // Fall back to what we sent
	}

	if h.debug {
		h.logger.Debug("🔐 Registered client with ID: %s\n", registeredClientID)
	}

	// Step 1: Call muster's /oauth/authorize endpoint
	// This starts the OAuth flow and redirects to the upstream Dex
	// State must be at least 32 characters for security
	musterState := fmt.Sprintf("muster-auth-test-%d-%d", time.Now().UnixNano(), time.Now().Unix())

	// Generate PKCE code verifier and challenge (required by OAuth 2.1)
	pkce, err := pkgoauth.GeneratePKCE()
	if err != nil {
		return nil, fmt.Errorf("failed to generate PKCE: %w", err)
	}

	authorizeURL := fmt.Sprintf("%s/oauth/authorize?response_type=code&client_id=%s&redirect_uri=%s&scope=%s&state=%s&code_challenge=%s&code_challenge_method=%s",
		baseURL,
		url.QueryEscape(registeredClientID),
		url.QueryEscape(musterRedirectURI),
		url.QueryEscape(scope),
		url.QueryEscape(musterState),
		url.QueryEscape(pkce.CodeChallenge),
		url.QueryEscape(pkce.CodeChallengeMethod),
	)
	authorizeURL += "&resource=" + url.QueryEscape(baseURL)

	if h.debug {
		h.logger.Debug("🔐 Calling muster authorize: %s\n", authorizeURL)
	}

	browser, err := newBrowser()
	if err != nil {
		return nil, err
	}
	dexAuthURL, err := approveClientConsent(ctx, browser, authorizeURL)
	if err != nil {
		return nil, err
	}

	if h.debug {
		h.logger.Debug("🔐 Got Dex auth URL: %s\n", dexAuthURL)
	}

	// Step 2: Parse the Dex auth URL to extract the state and redirect_uri
	parsedDexURL, err := url.Parse(dexAuthURL)
	if err != nil {
		return nil, fmt.Errorf("failed to parse Dex auth URL: %w", err)
	}

	dexState := parsedDexURL.Query().Get("state")
	dexRedirectURI := parsedDexURL.Query().Get("redirect_uri")
	dexScope := parsedDexURL.Query().Get("scope")
	codeChallenge := parsedDexURL.Query().Get("code_challenge")
	codeChallengeMethod := parsedDexURL.Query().Get("code_challenge_method")
	dexNonce := parsedDexURL.Query().Get("nonce")

	if dexState == "" {
		return nil, fmt.Errorf("no state in Dex auth URL")
	}

	if h.debug {
		h.logger.Debug("🔐 Dex state=%s..., redirect_uri=%s\n", dexState[:min(16, len(dexState))], dexRedirectURI)
	}

	// Step 3: Generate an auth code on the mock Dex server
	// If a subject was specified, use it to generate per-user tokens
	subject, _ := args["subject"].(string)
	if subject == "" {
		subject = "test-user-123"
	}
	authCode := musterOAuthServer.GenerateAuthCodeWithSubject(dexClientID, dexRedirectURI, dexScope, dexState, codeChallenge, codeChallengeMethod, subject, dexNonce)

	if h.debug {
		h.logger.Debug("🔐 Generated Dex auth code: %s...\n", authCode[:min(16, len(authCode))])
	}

	// Step 4: Call the Dex callback (which redirects to muster's callback)
	dexCallbackURL := fmt.Sprintf("%s?code=%s&state=%s", dexRedirectURI, url.QueryEscape(authCode), url.QueryEscape(dexState))

	if h.debug {
		h.logger.Debug("🔐 Calling Dex callback: %s\n", dexCallbackURL)
	}

	callbackReq, err := http.NewRequestWithContext(ctx, http.MethodGet, dexCallbackURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create callback request: %w", err)
	}

	callbackResp, err := browser.Do(callbackReq)
	if err != nil {
		return nil, fmt.Errorf("callback request failed: %w", err)
	}
	defer func() { _ = callbackResp.Body.Close() }()

	if h.debug {
		h.logger.Debug("🔐 Callback response status: %d\n", callbackResp.StatusCode)
	}

	// The callback should redirect with a muster authorization code.
	// We need to exchange that code for a muster access token so that
	// subsequent MCP requests use a token that is stored in muster's
	// token store (which maps access tokens to upstream provider tokens).
	if callbackResp.StatusCode < 200 || callbackResp.StatusCode >= 400 {
		return nil, fmt.Errorf("muster callback returned error status: %d", callbackResp.StatusCode)
	}

	// Extract the muster auth code from the redirect Location header
	location := callbackResp.Header.Get("Location")
	musterAuthCode := ""
	if location != "" {
		parsedLocation, err := url.Parse(location)
		if err == nil {
			musterAuthCode = parsedLocation.Query().Get("code")
		}
	}

	if musterAuthCode == "" {
		if h.debug {
			h.logger.Debug("🔐 No muster auth code in redirect, falling back to ID token store only\n")
		}
		return map[string]interface{}{
			api.FieldSuccess: true,
			api.FieldMessage: "Muster auth login completed - ID token stored for SSO forwarding",
			"oauth_server":   musterOAuthServerName,
			"issuer_url":     musterOAuthServerInfo.IssuerURL,
		}, nil
	}

	// Step 5: Exchange the muster auth code for a muster access token at /oauth/token.
	// This stores the upstream provider token under the muster access token key,
	// which is required for the access-token-keyed provider token lookup after refresh.
	tokenValues := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {musterAuthCode},
		"redirect_uri":  {musterRedirectURI},
		"client_id":     {registeredClientID},
		"code_verifier": {pkce.CodeVerifier},
		"resource":      {baseURL},
	}
	if err := addClientAssertion(tokenValues, assertionKey, registeredClientID, baseURL); err != nil {
		return nil, err
	}
	tokenResult, err := exchangeOAuthToken(ctx, baseURL+"/oauth/token", tokenValues)
	if err != nil {
		return nil, fmt.Errorf("code exchange failed: %w", err)
	}

	if h.debug {
		h.logger.Debug("🔐 Obtained muster access token, reconnecting MCP client\n")
	}

	h.currentInstance.MusterOAuthAccessToken = tokenResult.AccessToken
	h.loginSubjects[tokenResult.AccessToken] = subject
	if name, _ := args["name"].(string); name != "" {
		h.mintedTokens[name] = tokenResult.AccessToken
	}
	h.currentInstance.MusterOAuthSubject = subject
	h.currentInstance.MusterOAuthRefreshToken = tokenResult.RefreshToken
	h.currentInstance.MusterOAuthClientID = registeredClientID
	h.currentInstance.MusterOAuthAssertionKey = assertionKey
	if h.mcpClient != nil {
		_ = h.mcpClient.Close()
		newClient := NewMCPTestClientWithLogger(h.debug, h.logger)
		if err := newClient.ConnectWithAuth(ctx, h.currentInstance.Endpoint, tokenResult.AccessToken); err != nil {
			return nil, fmt.Errorf("failed to reconnect with muster access token: %w", err)
		}
		h.mcpClient = newClient
		// The current user's map entry follows, so as_user switches and a
		// later reconnect (test_restart_instance) find the live client.
		h.userClients[h.GetCurrentUserName()] = newClient
	}

	return map[string]interface{}{
		api.FieldSuccess: true,
		api.FieldMessage: "Muster auth login completed - ID token stored for SSO forwarding",
		"oauth_server":   musterOAuthServerName,
		"issuer_url":     musterOAuthServerInfo.IssuerURL,
	}, nil
}

// waitForToolVisibility polls the aggregator's list_tools meta-tool until the
// expected tool is present (when present=true) or absent (when present=false).
// This ensures that notification-driven capability updates have fully propagated
// before the test tool returns, eliminating the need for time-based
// wait_for_state in scenarios.
func (h *TestToolsHandler) waitForToolVisibility(ctx context.Context, expectedTool string, present bool) error {
	client := h.GetCurrentClient()
	if client == nil {
		return nil
	}

	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
	}

	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			if present {
				return fmt.Errorf("timed out waiting for tool %s to become visible", expectedTool)
			}
			return fmt.Errorf("timed out waiting for tool %s to be removed", expectedTool)
		case <-ticker.C:
			names, err := listToolNames(ctx, client)
			if err != nil {
				continue
			}
			found := false
			for _, t := range names {
				if t == expectedTool {
					found = true
					break
				}
			}
			if found == present {
				return nil
			}
		}
	}
}

// handleAddMockTool dynamically adds a tool to a running mock MCP HTTP server.
// The mcp-go library automatically sends notifications/tools/list_changed to all
// connected clients, triggering the aggregator's push-based tool refresh.
// This handler waits for the notification to propagate before returning.
//
// Args:
//   - server: Required. Name of the mock MCP server to add the tool to.
//   - tool_name: Required. Name of the new tool to add.
//   - tool_description: Optional. Description of the new tool.
func (h *TestToolsHandler) handleAddMockTool(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	serverName, ok := args["server"].(string)
	if !ok || serverName == "" {
		return nil, fmt.Errorf("server argument is required")
	}

	toolName, ok := args["tool_name"].(string)
	if !ok || toolName == "" {
		return nil, fmt.Errorf("tool_name argument is required")
	}

	if h.instanceManager == nil || h.currentInstance == nil {
		return nil, fmt.Errorf("instance manager or current instance not available")
	}

	description, _ := args["tool_description"].(string)

	toolConfig := mock.ToolConfig{
		Name:        toolName,
		Description: description,
		Responses: []mock.ToolResponse{
			{Response: map[string]interface{}{api.FieldStatus: "ok", "tool": toolName}},
		},
	}

	httpServer := h.instanceManager.GetMockHTTPServer(h.currentInstance.ID, serverName)
	if httpServer != nil {
		httpServer.AddDynamicTool(toolConfig)
	} else {
		protectedServer := h.instanceManager.GetProtectedMCPServer(h.currentInstance.ID, serverName)
		if protectedServer == nil {
			return nil, fmt.Errorf("mock server %s not found for instance %s (checked both HTTP and protected servers)", serverName, h.currentInstance.ID)
		}
		protectedServer.AddDynamicTool(toolConfig)
	}

	expectedToolName := fmt.Sprintf("x_%s_%s", serverName, toolName)
	if err := h.waitForToolVisibility(ctx, expectedToolName, true); err != nil {
		return nil, fmt.Errorf("tool added to mock server but notification did not propagate: %w", err)
	}

	if h.debug {
		h.logger.Debug("Added mock tool '%s' to server '%s'\n", toolName, serverName)
	}

	return map[string]interface{}{
		api.FieldSuccess: true,
		api.FieldMessage: fmt.Sprintf("Added tool '%s' to mock server '%s'", toolName, serverName),
		api.FieldServer:  serverName,
		"tool":           toolName,
	}, nil
}

// handleRemoveMockTool dynamically removes a tool from a running mock MCP HTTP server.
// The mcp-go library automatically sends notifications/tools/list_changed to all
// connected clients, triggering the aggregator's push-based tool refresh.
// This handler waits for the notification to propagate before returning.
//
// Args:
//   - server: Required. Name of the mock MCP server to remove the tool from.
//   - tool_name: Required. Name of the tool to remove.
func (h *TestToolsHandler) handleRemoveMockTool(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	serverName, ok := args["server"].(string)
	if !ok || serverName == "" {
		return nil, fmt.Errorf("server argument is required")
	}

	toolName, ok := args["tool_name"].(string)
	if !ok || toolName == "" {
		return nil, fmt.Errorf("tool_name argument is required")
	}

	if h.instanceManager == nil || h.currentInstance == nil {
		return nil, fmt.Errorf("instance manager or current instance not available")
	}

	httpServer := h.instanceManager.GetMockHTTPServer(h.currentInstance.ID, serverName)
	if httpServer != nil {
		httpServer.RemoveDynamicTool(toolName)
	} else {
		protectedServer := h.instanceManager.GetProtectedMCPServer(h.currentInstance.ID, serverName)
		if protectedServer == nil {
			return nil, fmt.Errorf("mock server %s not found for instance %s (checked both HTTP and protected servers)", serverName, h.currentInstance.ID)
		}
		protectedServer.RemoveDynamicTool(toolName)
	}

	expectedToolName := fmt.Sprintf("x_%s_%s", serverName, toolName)
	if err := h.waitForToolVisibility(ctx, expectedToolName, false); err != nil {
		return nil, fmt.Errorf("tool removed from mock server but notification did not propagate: %w", err)
	}

	if h.debug {
		h.logger.Debug("Removed mock tool '%s' from server '%s'\n", toolName, serverName)
	}

	return map[string]interface{}{
		api.FieldSuccess: true,
		api.FieldMessage: fmt.Sprintf("Removed tool '%s' from mock server '%s'", toolName, serverName),
		api.FieldServer:  serverName,
		"tool":           toolName,
	}, nil
}

// mockServerLifecycle is the part of a mock MCP HTTP server (plain or
// OAuth-protected) that the stop/start test tools drive.
type mockServerLifecycle interface {
	Stop(ctx context.Context) error
	StartOnPort(ctx context.Context, port int) error
	Port() int
	IsRunning() bool
	WaitForReady(ctx context.Context) error
}

// lookupMockServer finds the mock HTTP or protected MCP server of the current
// instance by the MCPServer name a scenario uses.
func (h *TestToolsHandler) lookupMockServer(serverName string) (mockServerLifecycle, error) {
	if h.instanceManager == nil || h.currentInstance == nil {
		return nil, fmt.Errorf("instance manager or current instance not available")
	}
	if httpServer := h.instanceManager.GetMockHTTPServer(h.currentInstance.ID, serverName); httpServer != nil {
		return httpServer, nil
	}
	if protectedServer := h.instanceManager.GetProtectedMCPServer(h.currentInstance.ID, serverName); protectedServer != nil {
		return protectedServer, nil
	}
	return nil, fmt.Errorf("mock server %s not found for instance %s (checked both HTTP and protected servers)", serverName, h.currentInstance.ID)
}

// handleStopMockServer stops a running mock MCP HTTP server. muster keeps the
// MCPServer definition and any pending-auth registry entry; a following
// core_service_restart finds the endpoint refusing connections and moves the
// service to failed/unreachable -- the state of a member whose backend is
// gone while its cached capabilities linger.
//
// Args:
//   - server: Required. Name of the mock MCP server to stop.
func (h *TestToolsHandler) handleStopMockServer(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	serverName, ok := args["server"].(string)
	if !ok || serverName == "" {
		return nil, fmt.Errorf("server argument is required")
	}
	srv, err := h.lookupMockServer(serverName)
	if err != nil {
		return nil, err
	}
	port := srv.Port()
	// Connected clients hold their notification streams open; the mock
	// servers force-close whatever has not drained when this context ends.
	stopCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := srv.Stop(stopCtx); err != nil {
		return nil, fmt.Errorf("failed to stop mock server %s: %w", serverName, err)
	}
	if h.debug {
		h.logger.Debug("Stopped mock server '%s' (port %d kept for restart)\n", serverName, port)
	}
	return map[string]interface{}{
		api.FieldSuccess: true,
		api.FieldMessage: fmt.Sprintf("Stopped mock server '%s'", serverName),
		api.FieldServer:  serverName,
		"port":           port,
	}, nil
}

// handleStartMockServer starts a mock MCP HTTP server that
// handleStopMockServer stopped, on the same port, and waits until it accepts
// connections.
//
// Args:
//   - server: Required. Name of the mock MCP server to start.
func (h *TestToolsHandler) handleStartMockServer(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	serverName, ok := args["server"].(string)
	if !ok || serverName == "" {
		return nil, fmt.Errorf("server argument is required")
	}
	srv, err := h.lookupMockServer(serverName)
	if err != nil {
		return nil, err
	}
	port := srv.Port()
	if !srv.IsRunning() {
		if err := srv.StartOnPort(ctx, port); err != nil {
			return nil, fmt.Errorf("failed to start mock server %s on port %d: %w", serverName, port, err)
		}
	}
	readyCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := srv.WaitForReady(readyCtx); err != nil {
		return nil, fmt.Errorf("mock server %s not ready on port %d: %w", serverName, port, err)
	}
	if h.debug {
		h.logger.Debug("Started mock server '%s' on port %d\n", serverName, port)
	}
	return map[string]interface{}{
		api.FieldSuccess: true,
		api.FieldMessage: fmt.Sprintf("Started mock server '%s' on port %d", serverName, port),
		api.FieldServer:  serverName,
		"port":           port,
	}, nil
}

// mockServerOutage is the part of a mock MCP HTTP server (plain or
// OAuth-protected) that the outage test tool drives.
type mockServerOutage interface {
	SetOutage(status, requests, retryAfter int, pings bool)
	OutageRemaining() int
}

// handleSetMockServerOutage makes a mock MCP HTTP server answer its next N
// requests with an HTTP status and serve normally afterwards. The server keeps
// listening, so muster's connection attempts get an HTTP response (504 by
// default) rather than a refused connection -- the shape of a gateway or
// tunnel in front of a healthy server failing for a while. One initialize
// attempt is one request, so requests counts failed attempts; requests of 0
// ends an outage early. The orchestrator's health-probe pings pass through
// uncounted unless pings is set, in which case the gateway fails them too.
//
// Args:
//   - server: Required. Name of the mock MCP server.
//   - requests: Required. Number of requests to answer with the status (0 clears).
//   - status: Optional. HTTP status to answer with (default 504).
//   - retry_after: Optional. Seconds to put in the Retry-After header of each
//     answer (default 0, no header), the way a 429 or 503 tells a client when
//     to come back.
//   - pings: Optional. Answer MCP pings with the status as well (default false).
func (h *TestToolsHandler) handleSetMockServerOutage(_ context.Context, args map[string]interface{}) (interface{}, error) {
	serverName, ok := args["server"].(string)
	if !ok || serverName == "" {
		return nil, fmt.Errorf("server argument is required")
	}
	requests, ok := intArg(args, "requests")
	if !ok || requests < 0 {
		return nil, fmt.Errorf("requests argument is required and must be a non-negative integer")
	}
	status := http.StatusGatewayTimeout
	if v, present := intArg(args, "status"); present {
		if v < 100 || v > 599 {
			return nil, fmt.Errorf("status must be an HTTP status code, got %d", v)
		}
		status = v
	}
	retryAfter := 0
	if v, present := intArg(args, "retry_after"); present {
		if v < 0 {
			return nil, fmt.Errorf("retry_after must be a non-negative number of seconds, got %d", v)
		}
		retryAfter = v
	}
	srv, err := h.lookupMockServer(serverName)
	if err != nil {
		return nil, err
	}
	gate, ok := srv.(mockServerOutage)
	if !ok {
		return nil, fmt.Errorf("mock server %s does not support outages", serverName)
	}
	pings, _ := args["pings"].(bool)
	gate.SetOutage(status, requests, retryAfter, pings)
	if h.debug {
		h.logger.Debug("Mock server '%s' answers its next %d requests with HTTP %d (retryAfter: %ds, pings included: %t)\n", serverName, requests, status, retryAfter, pings)
	}
	return map[string]interface{}{
		api.FieldSuccess: true,
		api.FieldMessage: fmt.Sprintf("Mock server '%s' answers its next %d requests with HTTP %d", serverName, requests, status),
		api.FieldServer:  serverName,
		"status":         status,
		"requests":       requests,
		"retryAfter":     retryAfter,
		"pings":          pings,
	}, nil
}

// intArg reads an integer argument that YAML or JSON may have delivered as
// int or float64.
func intArg(args map[string]interface{}, name string) (int, bool) {
	switch v := args[name].(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		return int(v), true
	default:
		return 0, false
	}
}

// handleCallMetaTool invokes a meta-tool directly on the aggregator MCP server,
// bypassing the call_tool wrapper that the standard scenario path uses. This is
// required because meta-tools (list_tools, describe_tool, filter_tools,
// list_core_tools, ...) are registered as first-class MCP tools and are not
// routed through call_tool / CallToolInternal.
//
// The meta-tool's JSON text result is parsed into a map so scenarios can assert
// on structured fields (e.g. total, truncated, tools.0.name) via json_path, and
// on raw substrings via contains / not_contains. When the meta-tool reports an
// error, it is surfaced as a Go error so `expected.success: false` and
// `error_contains` assertions work.
//
// Args:
//   - tool: Required. Name of the meta-tool to invoke (e.g. "filter_tools").
//   - arguments: Optional. Arguments object passed to the meta-tool.
func (h *TestToolsHandler) handleCallMetaTool(ctx context.Context, client MCPTestClient, args map[string]interface{}) (interface{}, error) {
	toolName, ok := args["tool"].(string)
	if !ok || toolName == "" {
		return nil, fmt.Errorf("tool argument is required")
	}

	var toolArgs map[string]interface{}
	if raw, ok := args["arguments"].(map[string]interface{}); ok {
		toolArgs = raw
	}

	if client == nil {
		return nil, fmt.Errorf("no MCP client available")
	}

	result, err := client.CallToolDirect(ctx, toolName, toolArgs)
	if err != nil {
		return nil, fmt.Errorf("meta-tool %s call failed: %w", toolName, err)
	}

	var text strings.Builder
	for _, content := range result.Content {
		if tc, ok := mcp.AsTextContent(content); ok {
			text.WriteString(tc.Text)
		}
	}

	if result.IsError {
		return nil, fmt.Errorf("meta-tool %s returned error: %s", toolName, text.String())
	}

	if h.debug {
		h.logger.Debug("🧪 meta-tool %s returned: %s\n", toolName, text.String())
	}

	// Meta-tools do not share one response shape: filter_tools returns an
	// object, the list_* tools return an array, and get_resource returns the
	// resource body verbatim. Objects are returned decoded so json_path can
	// resolve against them; anything else is handed back as raw text, which
	// contains / not_contains match on directly.
	var parsed map[string]interface{}
	if err := json.Unmarshal([]byte(text.String()), &parsed); err != nil {
		return text.String(), nil
	}

	return parsed, nil
}
