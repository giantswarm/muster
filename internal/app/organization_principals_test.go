package app

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/config"
)

func TestRegisterOrganizationPrincipals(t *testing.T) {
	t.Cleanup(func() { api.RegisterOrganizationPrincipals(nil) })
	principal := config.OrganizationPrincipalConfig{
		Organization: "bumblebee",
		Namespace:    "org-bumblebee",
		ClientID:     "bumblebee-principal",
		Toolset:      []string{"server:org-bumblebee/beekeeper"},
	}
	serverCfg := config.OAuthServerConfig{
		Enabled:                true,
		Provider:               "dex",
		Dex:                    config.DexConfig{IssuerURL: "https://dex.example.com", ClientID: "muster"},
		OrganizationPrincipals: []config.OrganizationPrincipalConfig{principal},
	}

	require.NoError(t, registerOrganizationPrincipals(serverCfg, "muster"))
	h := api.GetOrganizationPrincipals()
	require.NotNil(t, h)
	p, ok := h.PrincipalOf("org-bumblebee")
	require.True(t, ok)
	require.Equal(t, "muster", p.MusterNamespace)

	require.NoError(t, registerOrganizationPrincipals(config.OAuthServerConfig{}, "muster"))
	require.Nil(t, api.GetOrganizationPrincipals(), "without principals none is registered")

	disabled := serverCfg
	disabled.Enabled = false
	require.ErrorContains(t, registerOrganizationPrincipals(disabled, "muster"), "need muster's OAuth server")

	invalid := serverCfg
	invalid.OrganizationPrincipals = []config.OrganizationPrincipalConfig{{Organization: "bumblebee", Namespace: "org-bumblebee", ClientID: "muster", Toolset: principal.Toolset}}
	require.ErrorContains(t, registerOrganizationPrincipals(invalid, "muster"), "muster's own Dex client")

	// The allowlist reaches the registry, and one that does not validate
	// stops muster at start.
	listed := serverCfg
	listed.PrincipalAudiences = []config.PrincipalAudienceConfig{{Audience: "beekeeper", URLs: []string{"https://beekeeper.example.com/mcp"}}}
	require.NoError(t, registerOrganizationPrincipals(listed, "muster"))
	require.NoError(t, api.PrincipalAudienceRefusal("beekeeper", "https://BEEKEEPER.example.com:443/mcp/"))
	require.ErrorIs(t, api.PrincipalAudienceRefusal("beekeeper", "https://evil.example.com/mcp"), api.ErrPrincipalAudienceNotAllowed)
	ownClient := listed
	ownClient.PrincipalAudiences = []config.PrincipalAudienceConfig{{Audience: "muster", URLs: []string{"https://beekeeper.example.com/mcp"}}}
	require.ErrorContains(t, registerOrganizationPrincipals(ownClient, "muster"), "muster's own Dex client")
	withoutPrincipals := config.OAuthServerConfig{PrincipalAudiences: listed.PrincipalAudiences}
	require.ErrorContains(t, registerOrganizationPrincipals(withoutPrincipals, "muster"), "need organizationPrincipals")

	missingCA := serverCfg
	missingCA.ExtraCAFile = "/nonexistent/ca.pem"
	require.Error(t, registerOrganizationPrincipals(missingCA, "muster"))
}
