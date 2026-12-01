package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/giantswarm/muster/v5/internal/api"
)

// PollEvents performs an events/poll on the negotiated connection and
// returns its result as a map: the shape the organization principal's
// api.EventPoller callers read. An empty cursor starts from now.
// PollEventsTyped is the same call with the extension's types.
func (b *baseMCPClient) PollEvents(ctx context.Context, name string, args map[string]any, cursor string) (map[string]any, error) {
	req := api.MCPEventPollRequest{Name: name, Arguments: args}
	if cursor != "" {
		req.Cursor = &cursor
	}
	result, err := b.PollEventsTyped(ctx, req)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return nil, fmt.Errorf("encode events/poll result: %w", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode events/poll result: %w", err)
	}
	return out, nil
}
