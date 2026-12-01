package mcpserver

import (
	"context"
	"path/filepath"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/services"
)

func TestRestartStartFailure(t *testing.T) {
	command := filepath.Join(t.TempDir(), "missing-mcp-server")
	synctest.Test(t, func(t *testing.T) {
		service, err := NewService(&api.MCPServer{
			Name:    "restart-start-failure",
			Type:    api.MCPServerTypeStdio,
			Command: command,
		})
		require.NoError(t, err)

		require.ErrorContains(t, service.Restart(t.Context()), "failed to start")
		require.Equal(t, services.StateFailed, service.GetState())
		require.Equal(t, services.HealthUnhealthy, service.GetHealth())
	})
}

func TestRestartDeadlineDuringGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service, err := NewService(&api.MCPServer{
			Name:    "restart-deadline",
			Type:    api.MCPServerTypeStdio,
			Command: filepath.Join(t.TempDir(), "missing-mcp-server"),
		})
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(t.Context(), RestartGracePeriod/2)
		defer cancel()

		require.ErrorIs(t, service.Restart(ctx), context.DeadlineExceeded)
		require.Equal(t, services.StateUnknown, service.GetState())
		require.Equal(t, services.HealthUnknown, service.GetHealth())
	})
}
