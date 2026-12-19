package cmd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	"github.com/giantswarm/muster/v5/internal/agent"
	"github.com/giantswarm/muster/v5/internal/agent/oauth"
	"github.com/giantswarm/muster/v5/internal/api"
	pkgoauth "github.com/giantswarm/muster/v5/pkg/oauth"
)

func TestCLIAuthUsesTheResolvedPlatformServerKey(t *testing.T) {
	const key = "public-agents/slack"
	var connected atomic.Bool
	var statusReads atomic.Int32
	var unauthorized atomic.Bool
	server := mcpserver.NewMCPServer("auth fixture", "test", mcpserver.WithPromptCapabilities(false))
	server.AddResource(mcp.NewResource("auth://status", "authentication status"),
		func(_ context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
			statusReads.Add(1)
			body := `{"servers":[{"name":"public-agents/slack","status":"auth_required","auth_tool":"core_auth_login"}]}`
			if connected.Load() {
				body = `{"servers":[{"name":"public-agents/slack","status":"connected"}]}`
			}
			return []mcp.ResourceContents{mcp.TextResourceContents{
				URI: req.Params.URI, Text: body,
			}}, nil
		})
	server.AddTool(mcp.NewTool("list_tools", mcp.WithString("resolve_server")),
		func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			switch req.GetArguments()["resolve_server"] {
			case "slack":
				result := mcp.NewToolResultText("Server: " + key)
				result.Meta = mcp.NewMetaFromMap(map[string]any{"io.giantswarm.muster/resolved-server": key})
				return result, nil
			case "ambiguous":
				return mcp.NewToolResultError("ambiguous server: public-agents/ambiguous, shared-agents/ambiguous"), nil
			}
			return mcp.NewToolResultText(`{"tools":[]}`), nil
		})
	server.AddTool(mcp.NewTool("call_tool", mcp.WithString("name"), mcp.WithObject("arguments")),
		func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			args, _ := req.GetArguments()["arguments"].(map[string]any)
			if args["server"] != key || args[api.ExactAuthServerArg] != true {
				return mcp.NewToolResultError("expected the full platform server key"), nil
			}
			switch req.GetArguments()["name"] {
			case "core_auth_login":
				connected.Store(true)
				return mcp.NewToolResultText(`{"content":[{"type":"text","text":"https://example.test/authorize"}]}`), nil
			case "core_auth_logout":
				connected.Store(false)
				return mcp.NewToolResultText(`{"content":[{"type":"text","text":"Signed out"}]}`), nil
			default:
				return mcp.NewToolResultError("unexpected tool"), nil
			}
		})
	streamable := mcpserver.NewStreamableHTTPServer(server)
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if unauthorized.Load() {
			w.Header().Set("WWW-Authenticate", "Bearer")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		streamable.ServeHTTP(w, r)
	}))
	t.Cleanup(httpServer.Close)
	endpoint := httpServer.URL + "/mcp"
	testHome := t.TempDir()
	t.Setenv("HOME", testHome)
	t.Setenv(oauth.NoBrowserEnvVar, "1")
	tokenDir := filepath.Join(testHome, pkgoauth.DefaultTokenStorageDir)
	store, err := oauth.NewTokenStore(oauth.TokenStoreConfig{StorageDir: tokenDir, FileMode: true})
	require.NoError(t, err)
	require.NoError(t, store.StoreToken(pkgoauth.NormalizeServerURL(endpoint), "https://example.test", oauth.DefaultAgentClientID, &oauth2.Token{
		AccessToken: "fixture-access-token", TokenType: "Bearer", Expiry: time.Now().Add(time.Hour),
	}))
	handler := newTestAuthAdapter(t, tokenDir)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	previousQuiet := authQuiet
	authQuiet = false
	t.Cleanup(func() { authQuiet = previousQuiet })

	err = showMCPServerStatus(ctx, endpoint, "ambiguous")
	require.ErrorContains(t, err, "public-agents/ambiguous")
	assert.Zero(t, statusReads.Load(), "ambiguous selector is refused before the status resource is read")

	out := captureStdout(t, func() { err = showMCPServerStatus(ctx, endpoint, "slack") })
	require.NoError(t, err)
	assert.Contains(t, out, "MCP Server: "+key)

	out = captureStdout(t, func() { err = loginToMCPServer(ctx, handler, endpoint, "slack", false) })
	require.NoError(t, err)
	assert.True(t, connected.Load())
	assert.Contains(t, out, key+" authenticated successfully")

	out = captureStdout(t, func() { err = logoutFromMCPServer(ctx, handler, endpoint, "slack") })
	require.NoError(t, err)
	assert.False(t, connected.Load())
	assert.Contains(t, out, "Signed out of server '"+key+"'")

	before := statusReads.Load()
	unauthorized.Store(true)
	signInHandler := &recordingHandler{AuthHandler: handler, onRelogin: func() { unauthorized.Store(false) }}
	err = loginToMCPServer(ctx, signInHandler, endpoint, "ambiguous", false)
	require.ErrorContains(t, err, "public-agents/ambiguous")
	assert.Equal(t, 1, signInHandler.relogins, "the aggregator required a fresh session")
	assert.Equal(t, before, statusReads.Load(), "the retry checks ambiguity before reading auth status")
}

func TestAgentAutoSignInKeepsTheQueuedServerKey(t *testing.T) {
	server := mcpserver.NewMCPServer("queued auth fixture", "test")
	server.AddResource(mcp.NewResource("auth://status", "authentication status"),
		func(_ context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
			return []mcp.ResourceContents{mcp.TextResourceContents{
				URI: req.Params.URI, Text: `{"servers":[{"name":"slack","status":"auth_required","auth_tool":"core_auth_login"}]}`,
			}}, nil
		})
	var attempts atomic.Int32
	var platformSignIns atomic.Int32
	server.AddTool(mcp.NewTool("call_tool", mcp.WithString("name"), mcp.WithObject("arguments")),
		func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			attempts.Add(1)
			args, _ := req.GetArguments()["arguments"].(map[string]any)
			if req.GetArguments()["name"] != "core_auth_login" || args["server"] != "slack" {
				return mcp.NewToolResultError("unexpected sign-in target"), nil
			}
			// The queued local connector is gone. An unpinned request
			// would resolve to the platform connector at this point.
			if args[api.ExactAuthServerArg] != true {
				platformSignIns.Add(1)
			}
			return mcp.NewToolResultError("Server 'slack' not found."), nil
		})
	httpServer := httptest.NewServer(mcpserver.NewStreamableHTTPServer(server))
	t.Cleanup(httpServer.Close)
	logger := agent.NewDevNullLogger()
	client := agent.NewClient(httpServer.URL+"/mcp", logger, agent.TransportStreamableHTTP)
	require.NoError(t, client.Connect(t.Context()))
	t.Cleanup(func() { _ = client.Close() })

	triggerPendingRemoteAuth(t.Context(), client, logger)
	assert.EqualValues(t, 1, attempts.Load())
	assert.Zero(t, platformSignIns.Load())
}
