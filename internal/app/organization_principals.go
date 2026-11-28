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
// triggers and runs act as. Without any, nothing is registered and muster
// accepts no organization principal.
func registerOrganizationPrincipals(serverCfg config.OAuthServerConfig, musterNamespace string) error {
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
		Issuer:          serverCfg.Dex.IssuerURL,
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
	return nil
}
