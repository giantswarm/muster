package mcpevents

import (
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

func TestDecodeArguments(t *testing.T) {
	var args struct {
		Name  string `json:"name"`
		Count int    `json:"count"`
	}
	require.NoError(t, DecodeArguments(map[string]any{"name": "a", "count": 2}, &args))
	assert.Equal(t, "a", args.Name)
	assert.Equal(t, 2, args.Count)
	require.NoError(t, DecodeArguments(nil, &args), "no arguments are no error")

	for name, in := range map[string]map[string]any{
		"unknown argument": {"nam": "a"},
		"wrong type":       {"count": "two"},
	} {
		err := DecodeArguments(in, &args)
		e, ok := api.AsMCPEventError(err)
		require.True(t, ok, name)
		assert.Equal(t, mcp.INVALID_PARAMS, e.Code, name)
	}
}

func TestPollBounds(t *testing.T) {
	n := func(v int) *int { return &v }
	assert.Equal(t, DefaultMaxEvents, MaxEvents(api.MCPEventPollRequest{}))
	assert.Equal(t, DefaultMaxEvents, MaxEvents(api.MCPEventPollRequest{MaxEvents: n(0)}))
	assert.Equal(t, 3, MaxEvents(api.MCPEventPollRequest{MaxEvents: n(3)}))
	assert.Equal(t, MaxMaxEvents, MaxEvents(api.MCPEventPollRequest{MaxEvents: n(100000)}))

	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	assert.True(t, ReplaySince(api.MCPEventPollRequest{}, now).IsZero())
	ms := int64(90_000)
	assert.Equal(t, now.Add(-90*time.Second), ReplaySince(api.MCPEventPollRequest{MaxAgeMs: &ms}, now))
	assert.Equal(t, int64(1500), *Millis(1500 * time.Millisecond))
}
