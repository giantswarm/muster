package mcpserver

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

// principalAudienceRequest is a create request for a server that serves the
// organization principal only, of the given type.
func principalAudienceRequest(serverType api.MCPServerType) *api.MCPServerCreateRequest {
	return &api.MCPServerCreateRequest{
		Name: "beekeeper",
		Type: string(serverType),
		URL:  "https://beekeeper.example.com/mcp",
		Auth: &api.MCPServerAuth{PrincipalAudience: "beekeeper"},
	}
}

// TestPrincipalAudienceSurvivesTheConversionRoundTrip: a dropped field would
// serve the server to people through a shared client, so the plumbing through
// create, read and update is asserted directly.
func TestPrincipalAudienceSurvivesTheConversionRoundTrip(t *testing.T) {
	adapter := &Adapter{namespace: "muster"}

	crd := adapter.convertRequestToCRD(principalAudienceRequest(api.MCPServerTypeStreamableHTTP))
	require.NotNil(t, crd.Spec.Auth)
	assert.Equal(t, "beekeeper", crd.Spec.Auth.PrincipalAudience)

	info := convertCRDToInfo(crd)
	require.NotNil(t, info.Auth)
	assert.True(t, info.Auth.ServesOrganizationPrincipal())
	assert.True(t, info.Auth.UsesSessionAuth())

	assert.Equal(t, crd.Spec.Auth, convertAPIAuthToCRD(info.Auth))
}

// TestValidateMCPServerPrincipalAudience is the check core_mcpserver_create,
// update and validate run in both modes.
func TestValidateMCPServerPrincipalAudience(t *testing.T) {
	adapter := &Adapter{namespace: "muster"}

	require.NoError(t, adapter.validateMCPServer(adapter.convertRequestToCRD(principalAudienceRequest(api.MCPServerTypeStreamableHTTP))))

	err := adapter.validateMCPServer(adapter.convertRequestToCRD(principalAudienceRequest(api.MCPServerTypeSSE)))
	require.ErrorContains(t, err, `auth.principalAudience is only allowed when type is "streamable-http"`)
}
