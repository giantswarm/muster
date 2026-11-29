package aggregator

import (
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

func TestResolveServerTool(t *testing.T) {
	a := bareAggregator()
	tools := []mcp.Tool{
		mcp.NewTool("check", mcp.WithReadOnlyHintAnnotation(true)),
		mcp.NewTool("start", mcp.WithReadOnlyHintAnnotation(false)),
		{Name: "unannotated"},
	}
	require.NoError(t, a.registry.Register(t.Context(), ServerRegistration{Name: "fixture"}, &mockMCPClient{tools: tools}))
	require.NoError(t, a.registry.Register(t.Context(), ServerRegistration{Name: "org-a/fixture", Namespace: "org-a"}, &mockMCPClient{tools: tools}))
	require.NoError(t, a.registry.RegisterPendingAuth(PendingAuthRegistration{ServerRegistration: ServerRegistration{Name: "signed-out"}}))

	got, ok := a.ResolveServerTool("fixture", "check")
	require.True(t, ok)
	assert.Equal(t, api.ServerTool{Exposed: "x_fixture_check", ReadOnly: true}, got)

	server, original, err := a.registry.ResolveToolName(got.Exposed)
	require.NoError(t, err, "the exposed name routes back to the server's tool")
	assert.Equal(t, "fixture", server)
	assert.Equal(t, "check", original)

	got, ok = a.ResolveServerTool("fixture", "start")
	require.True(t, ok)
	assert.False(t, got.ReadOnly, "readOnlyHint false is not read-only")

	got, ok = a.ResolveServerTool("fixture", "unannotated")
	require.True(t, ok)
	assert.False(t, got.ReadOnly, "a tool without the hint is not read-only")

	for name, ref := range map[string][2]string{
		"unknown tool":        {"fixture", "missing"},
		"unknown server":      {"other", "check"},
		"another namespace":   {"org-a/fixture", "check"},
		"no server":           {"", "check"},
		"no tool":             {"fixture", ""},
		"a session's sign-in": {"signed-out", "check"},
	} {
		t.Run(name, func(t *testing.T) {
			_, ok := a.ResolveServerTool(ref[0], ref[1])
			assert.False(t, ok)
		})
	}
}
