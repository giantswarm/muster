package app

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/config"
)

// TestMCPServerScopeServesTheOrganizationsNamespaces: an installation with an
// organization principal and no namespace selector serves the principal's
// namespace, whose servers the principal calls; muster's own namespace is
// served anyway. A namespace selector keeps selecting what it selects.
func TestMCPServerScopeServesTheOrganizationsNamespaces(t *testing.T) {
	principals := []config.OrganizationPrincipalConfig{
		{Organization: "bumblebee", Namespace: "org-bumblebee"},
		{Organization: "muster", Namespace: "muster"},
	}

	t.Run("no organization principal and no selector", func(t *testing.T) {
		scope, err := mcpServerScope(&config.MusterConfig{}, "muster")
		require.NoError(t, err)
		assert.False(t, scope.ServesOtherNamespaces(), "muster serves its own namespace only")
	})

	t.Run("an organization principal and no selector", func(t *testing.T) {
		cfg := &config.MusterConfig{}
		cfg.Aggregator.OAuth.Server.OrganizationPrincipals = principals
		scope, err := mcpServerScope(cfg, "muster")
		require.NoError(t, err)
		assert.True(t, scope.ServesOtherNamespaces())
		assert.Equal(t, []string{"org-bumblebee"}, scope.Organizations)
		assert.False(t, scope.Namespaces.Any(), "no selector is made up: the namespace is served by its name")
	})

	t.Run("an organization principal and a selector", func(t *testing.T) {
		cfg := &config.MusterConfig{MCPServerNamespaceSelector: &config.LabelSelector{MatchLabels: map[string]string{"team": "a"}}}
		cfg.Aggregator.OAuth.Server.OrganizationPrincipals = principals
		scope, err := mcpServerScope(cfg, "muster")
		require.NoError(t, err)
		assert.Equal(t, []string{"org-bumblebee"}, scope.Organizations)
		require.Len(t, scope.Namespaces, 1)
		assert.Equal(t, "team=a", scope.Namespaces[0].String())
	})

	t.Run("an invalid selector", func(t *testing.T) {
		cfg := &config.MusterConfig{MCPServerSelector: &config.LabelSelector{MatchExpressions: []config.LabelSelectorRequirement{{Key: "team", Operator: "Near"}}}}
		_, err := mcpServerScope(cfg, "muster")
		require.ErrorContains(t, err, "mcpServerSelector")
	})
}
