package aggregator

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/approval"
)

func TestApprovalToolsOverMCPHTTP(t *testing.T) {
	person := api.SignInIdentity{Issuer: "https://dex.example", Subject: "alice"}
	store := approval.NewMemoryStore()
	pending := &api.ApprovalRequest{ID: "ABC123", Identity: person, SessionID: "agent-session", Arguments: "{}",
		Target:    api.ApprovalTarget{Kind: api.ApprovalTargetTool, Server: "example", Name: "change"},
		CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Minute)}
	_, err := store.Create(t.Context(), pending)
	require.NoError(t, err)
	aggregator := &AggregatorServer{}
	var reviewed, completed atomic.Int32
	decisions := &approval.DecisionAPI{
		Clients: []string{"backstage"}, Store: func() api.ApprovalStore { return store },
		ClientOf: func(context.Context) string { return "backstage" }, AgentCredential: aggregator.agentCredential,
		Workload: func(_ context.Context, token string) (string, error) {
			reviewed.Add(1)
			if token != "workload-proof" {
				return "", approval.ErrWorkloadNotAllowed
			}
			return "system:serviceaccount:backstage:backstage", nil
		},
		OnDecided: func(*api.ApprovalRequest) { completed.Add(1) },
	}
	api.RegisterApprovalTools(decisions)
	t.Cleanup(func() { api.RegisterApprovalTools(nil) })
	server := mcpserver.NewMCPServer("muster", "test", mcpserver.WithToolCapabilities(true))
	for _, name := range []string{"core_" + api.ApprovalGet, "core_" + api.ApprovalDecide} {
		server.AddTool(mcp.NewTool(name), func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return aggregator.callCoreToolDirectly(ctx, request.Params.Name, request.GetArguments())
		})
	}
	transport := mcpserver.NewStreamableHTTPServer(server, mcpserver.WithHTTPContextFunc(func(ctx context.Context, request *http.Request) context.Context {
		ctx = api.WithSignInIdentity(ctx, person)
		if request.Header.Get("X-Test-Actor") != "" {
			ctx = api.WithSessionID(ctx, api.ActorSessionPrefix+"agent/session")
		}
		return httpRequestContext(ctx, request)
	}))
	endpoint := httptest.NewServer(transport)
	t.Cleanup(endpoint.Close)
	call := func(name, proof string, actor bool, arguments map[string]any) *mcp.CallToolResult {
		t.Helper()
		payload, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{
			"name": name, "arguments": arguments, "_meta": map[string]any{
				"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
				"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "portal", "version": "test"},
				"io.modelcontextprotocol/clientCapabilities": map[string]any{},
			},
		}})
		require.NoError(t, err)
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint.URL+"/mcp", bytes.NewReader(payload))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
		request.Header.Set("MCP-Protocol-Version", "2026-07-28")
		request.Header.Set("Mcp-Method", "tools/call")
		request.Header.Set("Mcp-Name", name)
		if proof != "" {
			request.Header.Set(api.ApprovalClientHeader, proof)
		}
		if actor {
			request.Header.Set("X-Test-Actor", "true")
		}
		response, err := endpoint.Client().Do(request)
		require.NoError(t, err)
		defer func() { require.NoError(t, response.Body.Close()) }()
		require.Equal(t, http.StatusOK, response.StatusCode)
		var message struct {
			Result *mcp.CallToolResult `json:"result"`
			Error  any                 `json:"error"`
		}
		require.NoError(t, json.NewDecoder(response.Body).Decode(&message))
		if actor {
			require.NotNil(t, message.Error)
			require.Nil(t, message.Result)
			return nil
		}
		require.Nil(t, message.Error)
		require.NotNil(t, message.Result)
		return message.Result
	}
	view := call("core_"+api.ApprovalGet, "workload-proof", false, map[string]any{"id": pending.ID})
	require.False(t, view.IsError)
	require.EqualValues(t, 1, reviewed.Load())
	withoutProof := call("core_"+api.ApprovalGet, "", false, map[string]any{"id": pending.ID, "workloadToken": "workload-proof"})
	require.True(t, withoutProof.IsError)
	require.EqualValues(t, 1, reviewed.Load())
	actor := call("core_"+api.ApprovalDecide, "workload-proof", true, map[string]any{"id": pending.ID, "decision": "approve", "digest": approval.DisplayDigest(pending, "")})
	require.Nil(t, actor)
	require.Zero(t, completed.Load())
	decision := call("core_"+api.ApprovalDecide, "workload-proof", false, map[string]any{"id": pending.ID, "decision": "approve", "digest": approval.DisplayDigest(pending, "")})
	require.False(t, decision.IsError)
	require.EqualValues(t, 1, completed.Load())
	stored, err := store.Get(t.Context(), pending.ID)
	require.NoError(t, err)
	require.Equal(t, api.ApprovalStatusApproved, stored.Status)
}
