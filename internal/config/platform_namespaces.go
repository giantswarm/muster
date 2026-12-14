package config

import (
	"fmt"
	"slices"
)

// ValidatePlatformNamespaces checks platformNamespaces: each entry is a
// namespace name, named once, neither muster's own namespace nor the
// namespace of an organization principal. An organization's servers keep the
// namespace in their exposed names, which tells two organizations'
// connectors apart; a platform namespace drops it.
func ValidatePlatformNamespaces(namespaces []string, musterNamespace string, principals []OrganizationPrincipalConfig) error {
	var organizations []string
	for _, p := range principals {
		organizations = append(organizations, p.Namespace)
	}
	for i, namespace := range namespaces {
		switch {
		case !kubernetesName.MatchString(namespace):
			return fmt.Errorf("platformNamespaces[%d] %q is not a namespace name", i, namespace)
		case namespace == musterNamespace:
			return fmt.Errorf("platformNamespaces[%d] %q is muster's own namespace, whose servers carry no namespace in their names already: remove it", i, namespace)
		case slices.Contains(namespaces[:i], namespace):
			return fmt.Errorf("platformNamespaces[%d] %q is named twice", i, namespace)
		case slices.Contains(organizations, namespace):
			return fmt.Errorf("platformNamespaces[%d] %q is the namespace of an organization principal: an organization's servers keep the namespace in their exposed names, so it cannot be a platform namespace", i, namespace)
		}
	}
	return nil
}
