package app

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/config"
)

func TestServerReadyWait(t *testing.T) {
	for raw, want := range map[string]time.Duration{
		"":       config.DefaultServerReadyWait,
		"0":      0,
		"0s":     0,
		"3s":     3 * time.Second,
		"1500ms": 1500 * time.Millisecond,
	} {
		got, err := serverReadyWait(raw)
		require.NoError(t, err, raw)
		require.Equal(t, want, got, raw)
	}
	require.Equal(t, 3*time.Second, config.DefaultServerReadyWait)
	for _, bad := range []string{"soon", "-1s", "3"} {
		_, err := serverReadyWait(bad)
		require.Error(t, err, bad)
	}
}
