package metatools

import (
	"testing"

	"github.com/giantswarm/muster/v5/internal/api"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListTools_NamesTheServersStillConnecting(t *testing.T) {
	handler := signedOutCatalogue()
	handler.connecting = []string{"alpha"}
	defer registerMockHandler(handler)()
	p := NewProvider()

	for _, tool := range []string{"list_tools", "filter_tools"} {
		result, err := p.ExecuteTool(withHeader("", false), tool, nil)
		require.NoError(t, err)
		assert.Equal(t, []string{"alpha"}, decodeFilterTools(t, result).Connecting, tool)
	}

	handler.connecting = nil
	result, err := p.ExecuteTool(withHeader("", false), "list_tools", nil)
	require.NoError(t, err)
	_, present := decode(t, result)["connecting"]
	assert.False(t, present, "a listing with no server connecting carries no connecting field")
}

func TestCallTool_WithAToolsetAnswersRetryForAServerStillConnecting(t *testing.T) {
	handler := signedOutCatalogue()
	handler.connecting = []string{"alpha"}
	defer registerMockHandler(handler)()
	p := NewProvider()

	result, err := p.ExecuteTool(withHeader("server:alpha", true), "call_tool", map[string]any{"name": "x_alpha_ping"})
	require.NoError(t, err)
	assert.True(t, result.IsError)
	assert.Equal(t, (&api.ServerConnectingError{Server: "alpha"}).Error(), errorText(t, result))
	assert.Empty(t, handler.called, "the call is not dispatched")

	result, err = p.ExecuteTool(withHeader("server:k8s", true), "call_tool", map[string]any{"name": "x_other_ping"})
	require.NoError(t, err)
	assert.Contains(t, errorText(t, result), "outside the toolset", "a server not connecting is refused as before")
}
