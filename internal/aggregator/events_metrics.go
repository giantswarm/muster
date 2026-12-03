package aggregator

import (
	"context"
	"errors"
	"sync"

	"github.com/mark3labs/mcp-go/mcp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/mcpevents"
	"github.com/giantswarm/muster/v5/pkg/logging"
	"github.com/giantswarm/muster/v5/pkg/observability"
)

// The outcomes of a poll of one of muster's own event types, the values of
// the outcome attribute of muster.mcp_events.polls: ok, truncated (the
// cursor was behind what the source keeps), the name of the refusal, or
// error (anything else, which the poller retries).
const (
	pollOutcomeTruncated         = "truncated"
	pollOutcomeInvalidParams     = "invalid_params"
	pollOutcomeNotFound          = "not_found"
	pollOutcomeForbidden         = "forbidden"
	pollOutcomeResourceExhausted = "resource_exhausted"
	pollOutcomeUnsupported       = "unsupported"
)

var (
	ownPollsOnce sync.Once
	ownPolls     metric.Int64Counter
)

// ownPollCounter is muster.mcp_events.polls, exported via the Prometheus
// OTel exporter as muster_mcp_events_polls_total{event, outcome}; nil when
// it cannot be created.
func ownPollCounter() metric.Int64Counter {
	ownPollsOnce.Do(func() {
		var err error
		ownPolls, err = otel.Meter(observability.TracerName).Int64Counter("muster.mcp_events.polls",
			metric.WithDescription("Number of polls of muster's own MCP event types, by event type and outcome, whether a client polled or a stream did."),
			metric.WithUnit("{poll}"),
		)
		if err != nil {
			logging.Warn("Aggregator", "create muster.mcp_events.polls counter: %v", err)
		}
	})
	return ownPolls
}

// countedPoll is the poll of one of muster's own event sources, counted.
func countedPoll(source api.MCPEventSource) mcpevents.PollFunc {
	return func(ctx context.Context, req api.MCPEventPollRequest) (*api.MCPEventPollResult, error) {
		res, err := source.PollEvents(ctx, req)
		if counter := ownPollCounter(); counter != nil && !errors.Is(err, context.Canceled) {
			counter.Add(ctx, 1, metric.WithAttributes(
				attribute.String("event", req.Name),
				attribute.String("outcome", pollOutcome(res, err)),
			))
		}
		return res, err
	}
}

// pollOutcome classifies a poll's answer.
func pollOutcome(res *api.MCPEventPollResult, err error) string {
	if err == nil {
		if res != nil && res.Truncated {
			return pollOutcomeTruncated
		}
		return outcomeOK
	}
	e, ok := api.AsMCPEventError(err)
	if !ok {
		return outcomeError
	}
	switch e.Code {
	case mcp.INVALID_PARAMS:
		return pollOutcomeInvalidParams
	case api.MCPEventsNotFound:
		return pollOutcomeNotFound
	case api.MCPEventsForbidden:
		return pollOutcomeForbidden
	case api.MCPEventsResourceExhausted:
		return pollOutcomeResourceExhausted
	case api.MCPEventsUnsupported:
		return pollOutcomeUnsupported
	}
	return outcomeError
}
