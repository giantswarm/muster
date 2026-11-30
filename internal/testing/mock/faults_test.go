package mock

import (
	"context"
	"testing"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseFault(t *testing.T) {
	for _, f := range Faults {
		parsed, err := ParseFault(string(f))
		require.NoError(t, err)
		assert.Equal(t, f, parsed)
	}
	_, err := ParseFault("flaky")
	require.ErrorContains(t, err, `unknown fault "flaky"`)
}

// TestFaultTableTakeOrderAndTimes: a tool's own fault answers first and
// counts down; spent, the server-wide one answers; a fault without times
// answers until cleared; a replaced fault answers no more.
func TestFaultTableTakeOrderAndTimes(t *testing.T) {
	var table faultTable
	require.Nil(t, table.take("open"), "nothing armed")

	table.set("", FaultTransient, 0, "")
	table.set("open", FaultBug, 2, "broke")
	for range 2 {
		fault := table.take("open")
		require.NotNil(t, fault)
		assert.Equal(t, FaultBug, fault.kind)
		assert.Equal(t, "broke", fault.message)
	}
	for _, tool := range []string{"open", "open", "check"} {
		fault := table.take(tool)
		require.NotNil(t, fault)
		assert.Equal(t, FaultTransient, fault.kind, tool)
		assert.Equal(t, "Service Unavailable", fault.message, "the default message of a transient fault")
	}

	table.set("", FaultRefusal, 1, "")
	assert.Equal(t, FaultRefusal, table.take("check").kind, "a fault armed again replaces the old one")
	assert.Equal(t, "the backend refused the call", FaultRefusal.defaultMessage())
	assert.Nil(t, table.take("check"), "the replacement's one call is spent")

	cleared, released := table.clear("open")
	assert.Equal(t, 1, cleared)
	assert.Zero(t, released)
	cleared, _ = table.clear("")
	assert.Equal(t, 1, cleared)
	assert.Nil(t, table.take("open"))
}

// TestFaultTableHold: a hold ends with the caller (false) or with the fault
// cleared or replaced (true).
func TestFaultTableHold(t *testing.T) {
	var table faultTable
	table.set("open", FaultHang, 0, "")
	fault := table.take("open")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	assert.False(t, table.hold(ctx, fault), "a caller that gave up is not answered")

	table.set("open", FaultHang, 0, "")
	assert.True(t, table.hold(context.Background(), fault), "replacing the fault lets its held calls through")

	replacement := table.take("open")
	table.clear("")
	assert.True(t, table.hold(context.Background(), replacement), "clearing lets the held calls through")
}

// TestToolFaultsOnSSE: on the SSE transport the call's answer travels on the
// event stream, not on the POST; refusal and bug are answered there all the
// same, as the tool result and the JSON-RPC error.
func TestToolFaultsOnSSE(t *testing.T) {
	srv := startRecordingMock(t, HTTPTransportSSE)
	c, err := client.NewSSEMCPClient(srv.Endpoint())
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	require.NoError(t, c.Start(t.Context()))
	_, err = c.Initialize(t.Context(), mcp.InitializeRequest{})
	require.NoError(t, err)

	call := mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "open", Arguments: map[string]any{"title": "t"}}}
	result, err := c.CallTool(t.Context(), call)
	require.NoError(t, err)
	require.NotNil(t, result.Meta, "the response's meta is the result's _meta on SSE too")
	assert.EqualValues(t, 120000, result.Meta.AdditionalFields["nextPollMs"])

	require.NoError(t, srv.SetToolFault("open", FaultRefusal, 1, "not found"))
	result, err = c.CallTool(t.Context(), call)
	require.NoError(t, err)
	assert.True(t, result.IsError)
	assert.Equal(t, "not found", result.Content[0].(mcp.TextContent).Text)

	require.NoError(t, srv.SetToolFault("open", FaultBug, 1, "the edge broke"))
	_, err = c.CallTool(t.Context(), call)
	require.ErrorContains(t, err, "the edge broke")

	assert.Equal(t, []string{"ok", "refusal", "bug"}, answers(srv.Calls(), "open"))
}
