package app

import (
	"crypto/x509"
	"fmt"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/config"
	"github.com/giantswarm/muster/v5/internal/principal"
	"github.com/giantswarm/muster/v5/pkg/logging"
	"github.com/giantswarm/muster/v5/pkg/tlsutil"
)

// registerOrganizationPrincipals registers the organization principals of
// muster's OAuth server configuration: the identities organizations'
// triggers and runs act as, and the tool server URLs their tokens may be sent
// to (principalAudiences). Without any, nothing is registered and muster
// accepts no organization principal.
func registerOrganizationPrincipals(serverCfg config.OAuthServerConfig, musterNamespace string) error {
	if err := config.ValidatePrincipalAudiences(serverCfg.PrincipalAudiences, serverCfg.OrganizationPrincipals, serverCfg.Dex.ClientID, serverCfg.OutboundPrivateHosts); err != nil {
		return err
	}
	if len(serverCfg.OrganizationPrincipals) == 0 {
		api.RegisterOrganizationPrincipals(nil)
		return nil
	}
	if !serverCfg.Enabled {
		return fmt.Errorf("organizationPrincipals need muster's OAuth server (aggregator.oauth.server.enabled)")
	}
	if err := config.ValidateOrganizationPrincipals(serverCfg.OrganizationPrincipals, serverCfg.Provider, serverCfg.Dex.IssuerURL, serverCfg.Dex.ClientID); err != nil {
		return err
	}
	var roots *x509.CertPool
	if serverCfg.ExtraCAFile != "" {
		pool, err := tlsutil.LoadCAPool(serverCfg.ExtraCAFile)
		if err != nil {
			return fmt.Errorf("organizationPrincipals: %w", err)
		}
		roots = pool
	}
	registry, err := principal.New(principal.Options{
		Principals:      serverCfg.OrganizationPrincipals,
		Audiences:       serverCfg.PrincipalAudiences,
		Dex:             serverCfg.Dex,
		MusterNamespace: musterNamespace,
		RootCAs:         roots,
	})
	if err != nil {
		return err
	}
	registry.Register()
	for _, p := range serverCfg.OrganizationPrincipals {
		logging.Info("Services", "Organization principal of %s: client %s, namespace %s, toolset %v, acts as itself: %t",
			p.Organization, p.ClientID, p.Namespace, p.Toolset, p.ClientSecret != nil)
	}
	for _, a := range serverCfg.PrincipalAudiences {
		logging.Info("Services", "Organization principals' token for audience %s may be sent to %v", a.Audience, a.URLs)
	}
	return nil
}

// registerGrantAppListing registers the MCP server URLs a person's grant of
// each provider App may be sent to (aggregator.providerApps[].serverURLs), for
// the MCPServers that name the App in spec.auth.grantApp. An App without
// serverURLs sends its grants to no such server. privateHosts are the
// installation's private destinations of every guarded namespace, which a
// listed URL may name over plain http.
func registerGrantAppListing(apps []config.ProviderAppConfig, privateHosts []string) error {
	if err := config.ValidateProviderAppServerURLs(apps, privateHosts); err != nil {
		return err
	}
	api.RegisterGrantAppListing(func(app, serverURL string) bool {
		return config.ProviderAppServerURLListed(apps, app, serverURL)
	})
	for _, app := range apps {
		if len(app.ServerURLs) > 0 {
			logging.Info("Services", "People's grants of provider App %s may be sent to %v", app.Name, app.ServerURLs)
		}
	}
	return nil
}
