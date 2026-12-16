//go:build linux

package testing

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseProcNetAddr(t *testing.T) {
	if !peerProcessSupported {
		t.Skip("Linux-only")
	}
	ip, port, ok := parseProcNetAddr("0100007F:1F90")
	require.True(t, ok)
	require.Equal(t, "127.0.0.1", ip.String())
	require.Equal(t, uint16(8080), port)
	ip, port, ok = parseProcNetAddr("00000000000000000000000001000000:0050")
	require.True(t, ok)
	require.Equal(t, "::1", ip.String())
	require.Equal(t, uint16(80), port)
	for _, bad := range []string{"", "zz:10", "0100007F", "0100:10", "0100007F:zz"} {
		_, _, ok = parseProcNetAddr(bad)
		require.False(t, ok, bad)
	}
}
