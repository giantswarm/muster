package app

import (
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"

	"github.com/giantswarm/muster/v5/internal/config"
)

// durableNamespaces returns the namespaces whose durable runs muster
// drives, the only ones its durable-run cache watches: its own and each
// configured organization principal's. A run in any other namespace may be
// another muster's, so this one never reads nor writes it.
func durableNamespaces(namespace string, principals []config.OrganizationPrincipalConfig) map[string]ctrlcache.Config {
	namespaces := map[string]ctrlcache.Config{namespace: {}}
	for _, p := range principals {
		namespaces[p.Namespace] = ctrlcache.Config{}
	}
	return namespaces
}
