package metatools

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

// The gate the aggregator asks for calls that do not come through call_tool
// (a workflow's steps, a run's calls) refuses with call_tool's words.
func TestRefuseOutsideToolset(t *testing.T) {
	defer registerMockHandler(toolsetFixture())()
	a := NewAdapter()

	ctx := withBound([]string{"preset:read-only"}, "", false)
	err := a.RefuseOutsideToolset(ctx, "x_k8s_delete", nil)
	require.Error(t, err)
	assert.Equal(t, `tool "x_k8s_delete" is outside the toolset [preset:read-only] bound to the session`, err.Error())
	assert.NoError(t, a.RefuseOutsideToolset(ctx, "x_k8s_get", nil))

	ctx = withBound([]string{"server:k8s"}, "preset:read-only", true)
	err = a.RefuseOutsideToolset(ctx, "x_k8s_delete", nil)
	require.Error(t, err, "a header narrows the bound toolset for the gate too")

	assert.NoError(t, a.RefuseOutsideToolset(context.Background(), "x_k8s_delete", nil), "no toolset bounds the request")

	err = a.RefuseOutsideToolset(withBound([]string{"preset:unknown"}, "", false), "x_k8s_get", nil)
	require.ErrorContains(t, err, "unknown preset")
}

func TestRegisterRegistersTheToolsetGate(t *testing.T) {
	a := NewAdapter()
	a.Register()
	t.Cleanup(func() {
		api.RegisterMetaTools(nil)
		api.RegisterToolsetGate(nil)
	})
	assert.Equal(t, api.ToolsetGate(a), api.GetToolsetGate())
}
