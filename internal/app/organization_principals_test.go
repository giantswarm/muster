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

	missingCA := serverCfg
	missingCA.ExtraCAFile = "/nonexistent/ca.pem"
	require.Error(t, registerOrganizationPrincipals(missingCA, "muster"))
}
