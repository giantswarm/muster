package aggregator

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/aggregator"
	"github.com/giantswarm/muster/v5/internal/api"
)

func TestAPIAdapterRegistersTheServerToolResolver(t *testing.T) {
	previousAggregator, previousResolver, previousIDJAGResolver := api.GetAggregator(), api.GetServerToolResolver(), api.GetIDJAGResolver()
	t.Cleanup(func() {
		api.RegisterAggregator(previousAggregator)
		api.RegisterServerToolResolver(previousResolver)
		api.RegisterIDJAGResolver(previousIDJAGResolver)
	})

	adapter := NewAPIAdapter(NewAggregatorService(aggregator.AggregatorConfig{Host: "localhost"}, nil, nil))
	adapter.Register()
	assert.Same(t, adapter, api.GetServerToolResolver())
	assert.Same(t, adapter, api.GetIDJAGResolver())

	_, ok := adapter.ResolveServerTool("", "fixture", "check")
	assert.False(t, ok, "an aggregator that has not started serves no tool")
	_, ok = NewAPIAdapter(nil).ResolveServerTool("", "fixture", "check")
	assert.False(t, ok)

	// The durable engine resolves a principal-served server's tools through
	// the registered resolver: it must list them as the principal does.
	principals, ok := api.GetServerToolResolver().(api.PrincipalServerToolResolver)
	require.True(t, ok, "the registered resolver resolves tools as the organization principal lists them")
	asPrincipal := api.WithOrganizationPrincipal(t.Context(), api.OrganizationPrincipal{Namespace: "org-a", ClientID: "org-a-principal"})
	_, ok = principals.ResolvePrincipalServerTool(asPrincipal, "fixture", "check")
	assert.False(t, ok, "an aggregator that has not started serves no tool")
	_, ok = NewAPIAdapter(nil).ResolvePrincipalServerTool(asPrincipal, "fixture", "check")
	assert.False(t, ok)
}
