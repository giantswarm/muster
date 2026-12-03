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

// organizationNamespaces are the namespaces with an organization principal,
// whose Workflows muster reads besides its own namespace's.
func organizationNamespaces() []string {
	principals := api.GetOrganizationPrincipals()
	if principals == nil {
		return nil
	}
	return principals.Namespaces()
}
