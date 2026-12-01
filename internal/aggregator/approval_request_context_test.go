package aggregator

import (
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

func TestApprovalProofIsReplacedOnEveryHTTPRequest(t *testing.T) {
	first := httptest.NewRequest("POST", "/mcp", nil)
	first.Header.Set(api.ApprovalClientHeader, "rotating-workload-proof")
	ctx := httpRequestContext(t.Context(), first)
	require.Equal(t, "rotating-workload-proof", api.ApprovalClientTokenFromContext(ctx))
	second := httptest.NewRequest("POST", "/mcp", nil)
	ctx = httpRequestContext(ctx, second)
	require.Empty(t, api.ApprovalClientTokenFromContext(ctx))
}
