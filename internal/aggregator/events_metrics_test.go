package aggregator

import (
	"context"
	"errors"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

func TestPollOutcome(t *testing.T) {
	for want, c := range map[string]struct {
		res *api.MCPEventPollResult
		err error
	}{
		outcomeOK:                    {res: &api.MCPEventPollResult{}},
		pollOutcomeTruncated:         {res: &api.MCPEventPollResult{Truncated: true}},
		pollOutcomeInvalidParams:     {err: api.NewMCPEventError(mcp.INVALID_PARAMS, "bad", nil)},
		pollOutcomeNotFound:          {err: api.NewMCPEventError(api.MCPEventsNotFound, "gone", nil)},
		pollOutcomeForbidden:         {err: api.NewMCPEventError(api.MCPEventsForbidden, "no", nil)},
		pollOutcomeResourceExhausted: {err: api.NewMCPEventError(api.MCPEventsResourceExhausted, "big", nil)},
		pollOutcomeUnsupported:       {err: api.NewMCPEventError(api.MCPEventsUnsupported, "webhook", nil)},
		outcomeError:                 {err: errors.New("database down")},
	} {
		assert.Equal(t, want, pollOutcome(c.res, c.err))
	}
	assert.Equal(t, outcomeError, pollOutcome(nil, api.NewMCPEventError(mcp.INTERNAL_ERROR, "x", nil)))
}

// countingSource answers every poll with its result.
type countingSource struct {
	api.MCPEventSource
	result *api.MCPEventPollResult
	polls  int
}

func (s *countingSource) PollEvents(context.Context, api.MCPEventPollRequest) (*api.MCPEventPollResult, error) {
	s.polls++
	return s.result, nil
}

func TestCountedPollPassesThePollOn(t *testing.T) {
	src := &countingSource{result: &api.MCPEventPollResult{HasMore: true}}
	res, err := countedPoll(src)(context.Background(), api.MCPEventPollRequest{Name: "core_schedule"})
	require.NoError(t, err)
	assert.Same(t, src.result, res)
	assert.Equal(t, 1, src.polls)
	assert.NotNil(t, ownPollCounter())
}
