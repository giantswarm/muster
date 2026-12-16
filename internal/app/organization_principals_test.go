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

// A principal audience's URL may be plain http for a host that
// outbound.privateHosts lists for every namespace; a host listed for some
// namespaces only does not widen it.
func TestRegisterOrganizationPrincipals_PlainHTTPForHostsOfEveryNamespaceOnly(t *testing.T) {
	t.Cleanup(func() { api.RegisterOrganizationPrincipals(nil) })
	register := func(entry config.PrivateHost) error {
		cfg := &Config{MusterConfig: &config.MusterConfig{
			Outbound: config.OutboundConfig{PrivateHosts: []config.PrivateHost{entry}},
			Aggregator: config.AggregatorConfig{OAuth: config.OAuthConfig{Server: config.OAuthServerConfig{
				Enabled:  true,
				Provider: "dex",
				Dex:      config.DexConfig{IssuerURL: "https://dex.example.com", ClientID: "muster"},
				OrganizationPrincipals: []config.OrganizationPrincipalConfig{{
					Organization: "bumblebee",
					Namespace:    "org-bumblebee",
					ClientID:     "bumblebee-principal",
					Toolset:      []string{"server:org-bumblebee/beekeeper"},
				}},
				PrincipalAudiences: []config.PrincipalAudienceConfig{{Audience: "beekeeper", URLs: []string{"http://tools.internal.example.com/mcp"}}},
			}}},
		}}
		return registerOrganizationPrincipals(mergeOAuthServerConfig(cfg), "muster")
	}

	require.NoError(t, register(config.PrivateHost{Host: "tools.internal.example.com"}))
	require.ErrorContains(t, register(config.PrivateHost{Host: "tools.internal.example.com", Namespaces: []string{"public-agents"}}), "is not an https URL")
}

// The provider Apps' serverURLs reach the grant listing, and a URL that does
// not validate stops muster at start. An App without serverURLs, as every App
// of an installation from before them, lists nothing.
func TestRegisterGrantAppListing(t *testing.T) {
	t.Cleanup(func() { api.RegisterGrantAppListing(nil) })
	apps := []config.ProviderAppConfig{
		{Name: "my-workspaces-app", Issuer: "https://github.com/apps/my-workspaces-app", ServerURLs: []string{"https://beekeeper.example.com/mcp"}},
		{Name: "gitlab", Issuer: "https://gitlab.example.com"},
	}

	require.NoError(t, registerGrantAppListing(apps, nil))
	require.NoError(t, api.GrantAppRefusal("my-workspaces-app", "https://BEEKEEPER.example.com:443/mcp/"))
	require.ErrorIs(t, api.GrantAppRefusal("my-workspaces-app", "https://evil.example.com/mcp"), api.ErrGrantAppNotAllowed)
	require.ErrorIs(t, api.GrantAppRefusal("gitlab", "https://beekeeper.example.com/mcp"), api.ErrGrantAppNotAllowed)

	require.NoError(t, registerGrantAppListing(nil, nil))
	require.ErrorIs(t, api.GrantAppRefusal("my-workspaces-app", "https://beekeeper.example.com/mcp"), api.ErrGrantAppNotAllowed)

	plain := []config.ProviderAppConfig{{Name: "my-workspaces-app", ServerURLs: []string{"http://tools.internal.example.com/mcp"}}}
	require.ErrorContains(t, registerGrantAppListing(plain, nil), "providerApps my-workspaces-app: serverURLs: \"http://tools.internal.example.com/mcp\" is not an https URL")
	require.NoError(t, registerGrantAppListing(plain, []string{"tools.internal.example.com"}))
}
