package aggregator

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/giantswarm/muster/v5/internal/aggregator"
	"github.com/giantswarm/muster/v5/internal/api"
)

func TestAPIAdapterRegistersTheServerToolResolver(t *testing.T) {
	previousAggregator, previousResolver := api.GetAggregator(), api.GetServerToolResolver()
	t.Cleanup(func() {
		api.RegisterAggregator(previousAggregator)
		api.RegisterServerToolResolver(previousResolver)
	})

	adapter := NewAPIAdapter(NewAggregatorService(aggregator.AggregatorConfig{Host: "localhost"}, nil, nil))
	adapter.Register()
	assert.Same(t, adapter, api.GetServerToolResolver())

	_, ok := adapter.ResolveServerTool("", "fixture", "check")
	assert.False(t, ok, "an aggregator that has not started serves no tool")
	_, ok = NewAPIAdapter(nil).ResolveServerTool("", "fixture", "check")
	assert.False(t, ok)
}
