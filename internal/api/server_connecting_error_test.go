package api

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestServerConnectingError(t *testing.T) {
	err := fmt.Errorf("call x_beta_ping: %w", &ServerConnectingError{Server: "beta"})

	var connecting *ServerConnectingError
	require.True(t, errors.As(err, &connecting))
	require.Equal(t, "beta", connecting.Server)
	require.Equal(t, "server beta is still connecting for this session: retry the call in a few seconds", connecting.Error())

	require.False(t, errors.As(errors.New("tool not found: x_beta_ping"), &connecting))
}
