package app

import (
	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/config"
)

// registerPlatformNamespaces records the namespaces whose servers expose
// names without the namespace (platformNamespaces), after it refuses an
// entry that is muster's own namespace or an organization principal's
// (config.ValidatePlatformNamespaces). Call it before the orchestrator
// registers any server.
func registerPlatformNamespaces(namespaces []string, musterNamespace string, principals []config.OrganizationPrincipalConfig) error {
	if err := config.ValidatePlatformNamespaces(namespaces, musterNamespace, principals); err != nil {
		return err
	}
	api.RegisterPlatformNamespaces(namespaces)
	return nil
}
