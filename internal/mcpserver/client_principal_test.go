package mcpserver

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPrincipalHTTPClientRequiresTokenOnEveryRequest(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		assert.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)

	var tokenErr error
	client := NewPrincipalHTTPClient(srv.URL, nil, nil, http.DefaultTransport, func(_ context.Context, dest string) (string, error) {
		require.Equal(t, srv.URL, dest)
		if tokenErr != nil {
			return "", tokenErr
		}
		return "test-token", nil
	})
	httpClient, err := client.httpClientFunc(t.Context())
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, srv.URL, nil)
	require.NoError(t, err)
	require.ErrorIs(t, httpClient.CheckRedirect(req, []*http.Request{req}), http.ErrUseLastResponse)
	res, err := httpClient.Do(req)
	require.NoError(t, err)
	require.NoError(t, res.Body.Close())
	require.Equal(t, int32(1), requests.Load())

	tokenErr = errors.New("renewal failed")
	_, err = httpClient.Do(req)
	require.ErrorIs(t, err, tokenErr)
	require.Equal(t, int32(1), requests.Load())
}
