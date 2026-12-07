package oauth

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// tracedClient changes only the transport of a copy: the timeout and redirect
// policy mcp-oauth set on its guarded client stay, and the client it was given
// is untouched.
func TestTracedClient_KeepsTheClientsPolicies(t *testing.T) {
	base := http.DefaultTransport
	checkRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	original := &http.Client{Transport: base, Timeout: 7 * time.Second, CheckRedirect: checkRedirect}

	traced := tracedClient(original)

	require.NotSame(t, original, traced)
	require.Equal(t, base, original.Transport)
	require.NotEqual(t, base, traced.Transport)
	require.Equal(t, 7*time.Second, traced.Timeout)
	require.NotNil(t, traced.CheckRedirect)
}
