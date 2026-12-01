package aggregator

import (
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

func TestApprovalWorkloadTokenIsReplacedOnEveryHTTPRequest(t *testing.T) {
	first := httptest.NewRequest("POST", "/mcp", nil)
	first.Header.Set(api.ApprovalWorkloadHeader, "rotating-workload-token")
	ctx := httpRequestContext(t.Context(), first)
	require.Equal(t, "rotating-workload-token", api.ApprovalWorkloadTokenFromContext(ctx))
	second := httptest.NewRequest("POST", "/mcp", nil)
	ctx = httpRequestContext(ctx, second)
	require.Empty(t, api.ApprovalWorkloadTokenFromContext(ctx))
}
