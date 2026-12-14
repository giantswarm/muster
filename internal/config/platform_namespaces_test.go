package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestValidatePlatformNamespaces: muster refuses to start with a platform
// namespace that is an organization principal's namespace (whose servers
// keep the namespace in their names), muster's own, named twice or not a
// namespace name.
func TestValidatePlatformNamespaces(t *testing.T) {
	const muster = "agent-platform"
	principals := []OrganizationPrincipalConfig{{Organization: "acme", Namespace: "org-acme"}}
	require.NoError(t, ValidatePlatformNamespaces(nil, muster, principals))
	require.NoError(t, ValidatePlatformNamespaces([]string{"public-agents"}, muster, principals))

	for name, tt := range map[string]struct {
		namespaces []string
		want       string
	}{
		"an organization principal's namespace": {[]string{"public-agents", "org-acme"}, `platformNamespaces[1] "org-acme" is the namespace of an organization principal`},
		"muster's own namespace":                {[]string{muster}, `platformNamespaces[0] "agent-platform" is muster's own namespace`},
		"a namespace named twice":               {[]string{"public-agents", "public-agents"}, `platformNamespaces[1] "public-agents" is named twice`},
		"not a namespace name":                  {[]string{"Public_Agents"}, `platformNamespaces[0] "Public_Agents" is not a namespace name`},
	} {
		t.Run(name, func(t *testing.T) {
			err := ValidatePlatformNamespaces(tt.namespaces, muster, principals)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}
