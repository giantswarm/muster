package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/giantswarm/muster/v5/internal/agent"
	"github.com/giantswarm/muster/v5/internal/agent/oauth"
	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/cli"
	"github.com/giantswarm/muster/v5/internal/config"
	"github.com/giantswarm/muster/v5/internal/metatools"
	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"

	"github.com/jedib0t/go-pretty/v6/text"
	"github.com/mark3labs/mcp-go/mcp"
)

// Auth wait timeout constants.
const (
	// DefaultAuthWaitTimeout is the default timeout for waiting for authentication to complete.
	DefaultAuthWaitTimeout = 2 * time.Minute
	// DefaultAuthPollInterval is the default interval for polling authentication status.
	DefaultAuthPollInterval = 500 * time.Millisecond
	// DefaultStatusCheckTimeout is the timeout for checking connection status and fetching resources.
	DefaultStatusCheckTimeout = 10 * time.Second
	// DefaultConnectTimeout bounds a connection made only to renew the access
	// token: the client's retries of a connection that did not reach the
	// aggregator, and one status check's time for the last attempt.
	DefaultConnectTimeout = agent.DefaultConnectRetryBudget + DefaultStatusCheckTimeout
)

// AuthHandlerOptions configures the auth handler creation.
type AuthHandlerOptions struct {
	// NoSilentRefresh disables silent re-authentication attempts.
	// When true, Login() always uses interactive authentication.
	NoSilentRefresh bool
}

// ensureAuthHandler ensures an auth handler is registered and returns it.
func ensureAuthHandler() (api.AuthHandler, error) {
	return ensureAuthHandlerWithOptions(AuthHandlerOptions{})
}

// ensureAuthHandlerWithOptions ensures an auth handler with options is registered and returns it.
// On success the handler is never nil, so callers only need to check the error.
//
// noSilentRefresh lives on the shared adapter rather than on the Login call, so
// applying opts here is last-writer-wins across callers, and no lock would fix
// that: ordering the writes does not bind a write to its own caller's later
// Login(). Only passing the option through Login() would make it per-caller.
// This is tolerable because no muster command registers more than once -- so no
// caller observes another's value -- and every command that logs in is a
// short-lived process.
func ensureAuthHandlerWithOptions(opts AuthHandlerOptions) (api.AuthHandler, error) {
	// Get-or-create in one atomic step. Doing this as GetAuthHandler, then
	// construct, then Register, then GetAuthHandler again leaves the composite
	// operation racy even though each call is individually synchronized:
	// concurrent callers would each build and publish their own adapter,
	// orphaning the losers without Close().
	handler, err := api.GetOrRegisterAuthHandler(func() (api.AuthHandler, error) {
		adapter, err := cli.NewAuthAdapterWithConfig(cli.AuthAdapterConfig{
			NoSilentRefresh: opts.NoSilentRefresh,
		})
		if err != nil {
			return nil, err
		}
		return adapter, nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to initialize authentication: %w", err)
	}

	// Apply this caller's option to whichever adapter is now registered, whether
	// we built it or found it. On the build path the factory has already set the
	// same value, so this only matters when an adapter was already registered.
	if adapter, ok := handler.(*cli.AuthAdapter); ok {
		adapter.SetNoSilentRefresh(opts.NoSilentRefresh)
	}

	return handler, nil
}

// getEndpointFromConfig returns the aggregator endpoint using context or config.
// It respects the precedence: --endpoint > --context > MUSTER_CONTEXT > current-context > config.
func getEndpointFromConfig() (string, error) {
	// Try to resolve endpoint from context first
	endpoint, err := cli.ResolveEndpoint(authEndpoint, authContext)
	if err != nil {
		return "", err
	}
	if endpoint != "" {
		return endpoint, nil
	}

	// Fall back to config-based resolution
	cfg, err := config.LoadConfig(authConfigPath)
	if err != nil {
		return "", fmt.Errorf("failed to load config: %w", err)
	}
	return cli.GetAggregatorEndpoint(&cfg), nil
}

// createConnectedClient creates and connects an authenticated client to the aggregator.
// Uses mcp-go's OAuth transport for automatic token injection.
// The caller is responsible for calling client.Close() when done.
func createConnectedClient(ctx context.Context, endpoint string) (*agent.Client, error) {
	client, err := createStatusClient(ctx, endpoint)
	if err != nil {
		return nil, err
	}

	if err := client.InitializeAndLoadData(ctx); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("failed to initialize client: %w", err)
	}

	return client, nil
}

// createStatusClient creates a lightweight client that can query resources
// without loading the full tool/resource/prompt caches. This avoids blocking
// on listTools which waits for all SSO connections to complete.
func createStatusClient(ctx context.Context, endpoint string) (*agent.Client, error) {
	logger := agent.NewDevNullLogger()
	agentTransportType := agent.TransportStreamableHTTP
	if strings.HasSuffix(endpoint, "/sse") {
		agentTransportType = agent.TransportSSE
	}

	client := agent.NewClient(endpoint, logger, agentTransportType)

	oauthCfg, agentStore, err := oauth.SetupOAuthConfig(endpoint)
	if err == nil {
		client.SetOAuthConfig(*oauthCfg, agentStore)
	}

	if err := client.Connect(ctx); err != nil {
		return nil, fmt.Errorf("failed to connect to aggregator: %w", err)
	}

	return client, nil
}

// tryMCPConnection attempts to connect to the aggregator via mcp-go client.
// The mcp-go transport handles token refresh automatically -- if the access
// token is expired but a refresh token exists, it will be refreshed
// transparently.
//
// The connection is established and immediately closed; the purpose is to
// let the mcp-go transport perform a token refresh as a side-effect. This
// is acceptable because it is only called on the `muster auth login`
// fast-path where no further aggregator interaction is needed.
func tryMCPConnection(ctx context.Context, handler api.AuthHandler, endpoint string) error {
	connCtx, cancel := context.WithTimeout(ctx, DefaultConnectTimeout)
	defer cancel()

	client, err := createStatusClient(connCtx, endpoint)
	if err != nil {
		return err
	}
	_ = client.Close()
	// Unconditionally invalidate: we cannot tell whether the transport
	// refreshed the token during the connection, so we always clear the
	// in-memory cache to ensure subsequent reads hit the file store.
	handler.InvalidateCache(endpoint)
	return nil
}

// ensureAuthenticatedAndGetStatus reads the session's auth status and
// triggers interactive login if the aggregator answers with a 401.
func ensureAuthenticatedAndGetStatus(ctx context.Context, handler api.AuthHandler, endpoint, selector string) (*pkgoauth.AuthStatusResponse, error) {
	handler.InvalidateCache(endpoint)
	authStatus, err := getAuthStatusFromAggregator(ctx, endpoint, selector)
	if err == nil {
		return authStatus, nil
	}

	if !pkgoauth.IsOAuthUnauthorizedError(err) {
		return nil, fmt.Errorf("failed to get authentication status: %w", err)
	}

	authPrintln("Authenticating to aggregator first...")
	verify := func() error {
		var err error
		authStatus, err = getAuthStatusFromAggregator(ctx, endpoint, "")
		return err
	}
	if err := signIn(ctx, handler, endpoint, false, verify); err != nil {
		return nil, fmt.Errorf("failed to authenticate to aggregator: %w", err)
	}
	if selector != "" {
		return getAuthStatusFromAggregator(ctx, endpoint, selector)
	}
	return authStatus, nil
}

// getAuthStatusFromAggregator queries the auth://status resource from the aggregator.
func getAuthStatusFromAggregator(ctx context.Context, aggregatorEndpoint, selector string) (*pkgoauth.AuthStatusResponse, error) {
	client, err := createConnectedClient(ctx, aggregatorEndpoint)
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Close() }()

	return readAuthStatus(ctx, client, selector)
}

// readAuthStatus narrows the session status to the requested server, if any.
// The status resource carries canonical keys. For a bare name absent from it,
// ask the aggregator to resolve the name within this same session's scope.
func readAuthStatus(ctx context.Context, client *agent.Client, selector string) (*pkgoauth.AuthStatusResponse, error) {
	status, err := parseAuthStatusResource(ctx, client)
	if err != nil || selector == "" {
		return status, err
	}
	server := findServerAuthStatus(status, selector)
	if server == nil && !api.IsTenantMCPServerKey(selector) {
		key, err := metatools.ResolveServerSelector(ctx, client.CallTool, selector)
		if err != nil {
			return nil, err
		}
		server = findServerAuthStatus(status, key)
	}
	if server == nil {
		return nil, fmt.Errorf("server '%s' not found. Use 'muster auth status' to see available servers", selector)
	}
	status.Servers = []pkgoauth.ServerAuthStatus{*server}
	return status, nil
}

// AuthWaitConfig configures how long to wait for authentication completion.
type AuthWaitConfig struct {
	// WaitForCompletion enables polling for auth completion.
	WaitForCompletion bool
	// Timeout is the maximum time to wait for completion.
	Timeout time.Duration
	// PollInterval is how often to check auth status.
	PollInterval time.Duration
}

// DefaultAuthWaitConfig returns a default configuration for auth waiting.
func DefaultAuthWaitConfig() AuthWaitConfig {
	return AuthWaitConfig{
		WaitForCompletion: true,
		Timeout:           DefaultAuthWaitTimeout,
		PollInterval:      DefaultAuthPollInterval,
	}
}

// triggerMCPServerAuthWithWait triggers the OAuth flow and optionally waits for completion.
func triggerMCPServerAuthWithWait(ctx context.Context, handler api.AuthHandler, aggregatorEndpoint, serverName, authTool string, waitCfg AuthWaitConfig) error {
	client, err := createConnectedClient(ctx, aggregatorEndpoint)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()

	// Call the auth tool with the server name as argument.
	// Per ADR-008, core_auth_login requires a "server" parameter to identify
	// which MCP server to authenticate to.
	args := map[string]interface{}{
		"server": serverName,
	}
	result, err := client.CallTool(ctx, authTool, args)
	if err != nil {
		return fmt.Errorf("failed to call auth tool: %w", err)
	}

	// Check if the response indicates already connected
	// This happens when the user has an existing session connection to this server
	if isAlreadyConnectedResponse(result) {
		authPrint("%s %s is already connected.\n", text.FgGreen.Sprint("✓"), serverName)
		authPrintln("Use 'muster auth logout --server " + serverName + "' to disconnect first if you want to re-authenticate with a different account.")
		return nil
	}

	// Extract the auth URL from the result
	authURL := extractAuthURL(result)
	if authURL == "" {
		return fmt.Errorf("auth tool did not return an auth URL")
	}

	// Open the browser; print the URL when the launch is disabled or fails.
	// The wait below continues either way.
	if oauth.OpenOrPrint(os.Stdout, authURL) {
		authPrintln("Opened the browser for authentication.")
	}

	// If waiting is enabled, poll until completion using the SAME client.
	// This is critical because the OAuth callback updates the session associated with
	// this client's connection. Using a different client would create a new session
	// that doesn't have the authenticated connection.
	if waitCfg.WaitForCompletion {
		authPrint("Waiting for %s authentication to complete...\n", serverName)
		if err := waitForServerAuthWithClient(ctx, client, serverName, waitCfg); err != nil {
			return err
		}
		authPrint("%s %s authenticated successfully.\n", text.FgGreen.Sprint("✓"), serverName)
	}

	return nil
}

// waitForServerAuthWithClient polls the auth://status resource until the server is connected.
// It uses the provided client to maintain the same session that initiated the OAuth flow.
// This is critical because the OAuth callback updates the session associated with this
// client's connection - using a different client would check a different session.
func waitForServerAuthWithClient(ctx context.Context, client *agent.Client, serverName string, cfg AuthWaitConfig) error {
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = 2 * time.Minute
	}
	pollInterval := cfg.PollInterval
	if pollInterval == 0 {
		pollInterval = 500 * time.Millisecond
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf(`timeout waiting for %s to authenticate

Please complete authentication in your browser, then run:
  muster auth login --server %s`, serverName, serverName)
		case <-ticker.C:
			status, err := getAuthStatusFromClient(ctx, client)
			if err != nil {
				// Transient error, keep polling
				continue
			}

			for _, srv := range status.Servers {
				if srv.Name == serverName {
					if srv.Status == pkgoauth.SessionServerStatusConnected {
						return nil
					}
					// Still waiting - auth_required or other state
					break
				}
			}
		}
	}
}

// getAuthStatusFromClient queries the auth://status resource using an existing client.
// This preserves the session ID, which is critical for checking per-session auth status.
func getAuthStatusFromClient(ctx context.Context, client *agent.Client) (*pkgoauth.AuthStatusResponse, error) {
	return parseAuthStatusResource(ctx, client)
}

// parseAuthStatusResource fetches and parses the auth://status MCP resource.
func parseAuthStatusResource(ctx context.Context, client *agent.Client) (*pkgoauth.AuthStatusResponse, error) {
	result, err := client.GetResource(ctx, "auth://status")
	if err != nil {
		return nil, fmt.Errorf("failed to get auth://status resource: %w", err)
	}

	if len(result.Contents) == 0 {
		return nil, fmt.Errorf("auth://status resource returned no content")
	}

	var responseText string
	for _, content := range result.Contents {
		if textContent, ok := mcp.AsTextResourceContents(content); ok {
			responseText = textContent.Text
			break
		}
	}

	if responseText == "" {
		return nil, fmt.Errorf("auth://status resource returned no text content")
	}

	var authStatus pkgoauth.AuthStatusResponse
	if err := json.Unmarshal([]byte(responseText), &authStatus); err != nil {
		return nil, fmt.Errorf("failed to parse auth status: %w", err)
	}

	return &authStatus, nil
}

// isAlreadyConnectedResponse checks if the auth tool result indicates the server is already connected.
// This happens when the user has an existing session connection to the server,
// or when SSO via Token Forwarding or Token Exchange succeeded.
//
// In both cases, the server returns a success message without an auth URL,
// which we should handle gracefully instead of treating as an error.
func isAlreadyConnectedResponse(result *mcp.CallToolResult) bool {
	if result == nil || len(result.Content) == 0 {
		return false
	}

	for _, content := range result.Content {
		if textContent, ok := mcp.AsTextContent(content); ok {
			// Check for various "already connected" or "successfully connected" markers
			// using constants defined in api.AuthMsg* for consistency
			msg := textContent.Text
			if strings.Contains(msg, api.AuthMsgAlreadyConnected) ||
				strings.Contains(msg, api.AuthMsgSuccessfullyConnected) ||
				strings.Contains(msg, api.AuthMsgAlreadyAuthenticated) {
				return true
			}
		}
	}

	return false
}

// extractAuthURL extracts the authentication URL from a tool call result.
func extractAuthURL(result *mcp.CallToolResult) string {
	if result == nil || len(result.Content) == 0 {
		return ""
	}

	for _, content := range result.Content {
		if textContent, ok := mcp.AsTextContent(content); ok {
			// Try to parse as JSON first
			var authResp struct {
				AuthURL string `json:"auth_url"`
			}
			if err := json.Unmarshal([]byte(textContent.Text), &authResp); err == nil && authResp.AuthURL != "" {
				return authResp.AuthURL
			}

			// Fallback: look for URL pattern in the text
			lines := strings.Split(textContent.Text, "\n")
			for _, line := range lines {
				line = strings.TrimSpace(line)
				if strings.HasPrefix(line, "http://") || strings.HasPrefix(line, "https://") {
					return line
				}
			}
		}
	}

	return ""
}

// SSO wait timeout constants.
const (
	// DefaultSSOWaitTimeout is the maximum time to wait for SSO completion after login.
	DefaultSSOWaitTimeout = 30 * time.Second
	// DefaultSSOPollInterval is how often to check SSO status during the wait.
	DefaultSSOPollInterval = 500 * time.Millisecond
)

// waitForSSOCompletion polls auth://status until no servers are in sso_pending state.
// It reuses a single connected client for all polls to avoid creating many connections.
// The optional progressFn is called on each poll with the current status.
// Returns the final auth status (which may still contain sso_pending servers on timeout).
func waitForSSOCompletion(ctx context.Context, handler api.AuthHandler, endpoint string, progressFn func(*pkgoauth.AuthStatusResponse)) (*pkgoauth.AuthStatusResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, DefaultSSOWaitTimeout)
	defer cancel()

	client, err := createStatusClient(ctx, endpoint)
	if err != nil {
		return nil, fmt.Errorf("failed to connect for SSO status check: %w", err)
	}
	defer func() { _ = client.Close() }()

	ticker := time.NewTicker(DefaultSSOPollInterval)
	defer ticker.Stop()

	var lastStatus *pkgoauth.AuthStatusResponse

	for {
		select {
		case <-ctx.Done():
			return lastStatus, ctx.Err()
		case <-ticker.C:
			status, err := parseAuthStatusResource(ctx, client)
			if err != nil {
				continue // transient error, keep polling
			}
			lastStatus = status
			if progressFn != nil {
				progressFn(status)
			}
			if !hasSSOPending(status) {
				return status, nil
			}
		}
	}
}

// countSSOProgress counts connected and total SSO-enabled servers from an auth status response.
func countSSOProgress(status *pkgoauth.AuthStatusResponse) (connected, total int) {
	if status == nil {
		return 0, 0
	}
	for _, srv := range status.Servers {
		if !srv.TokenForwardingEnabled && !srv.TokenExchangeEnabled {
			continue
		}
		total++
		if srv.Status == pkgoauth.SessionServerStatusConnected {
			connected++
		}
	}
	return connected, total
}

// hasSSOPending returns true if any server in the auth status response is in sso_pending state.
func hasSSOPending(status *pkgoauth.AuthStatusResponse) bool {
	if status == nil {
		return false
	}
	for _, srv := range status.Servers {
		if srv.Status == pkgoauth.SessionServerStatusSSOPending {
			return true
		}
	}
	return false
}

// formatDuration formats a duration in a human-readable way.
func formatDuration(d time.Duration) string {
	if d < 0 {
		return "expired"
	}
	if d < time.Minute {
		return "< 1 minute"
	}
	if d < time.Hour {
		minutes := int(d.Minutes())
		if minutes == 1 {
			return "1 minute"
		}
		return fmt.Sprintf("%d minutes", minutes)
	}
	if d < 24*time.Hour {
		hours := int(d.Hours())
		if hours == 1 {
			return "1 hour"
		}
		return fmt.Sprintf("%d hours", hours)
	}
	days := int(d.Hours() / 24)
	if days == 1 {
		return "1 day"
	}
	return fmt.Sprintf("%d days", days)
}

// formatExpiryWithDirection formats a time as "in X" or "expired X ago".
func formatExpiryWithDirection(expiresAt time.Time) string {
	remaining := time.Until(expiresAt)
	if remaining > 0 {
		return "in " + formatDuration(remaining)
	}
	// Token is expired
	expiredAgo := -remaining
	return text.FgYellow.Sprintf("expired %s ago", formatDuration(expiredAgo))
}
