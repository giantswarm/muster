package api

import "context"

// EventPoller is the events/poll extension of an organization-visible MCP
// server. The aggregator authorizes the principal against the source server.
type EventPoller interface {
	PollEvents(ctx context.Context, server, name string, args map[string]any, cursor string) (map[string]any, error)
}
