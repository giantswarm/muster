package aggregator

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/giantswarm/muster/v5/internal/api"
)

// PollEvents issues a native MCP request. A server-wide grant is required:
// a selector granting one tool on a server does not grant its event streams.
func (a *AggregatorServer) PollEvents(ctx context.Context, server, name string, args map[string]any, cursor string) (map[string]any, error) {
	p, ok := api.OrganizationPrincipalFromContext(ctx)
	if !ok {
		return nil, errors.New("events/poll requires an organization principal")
	}
	if server == "" || strings.Contains(server, "/") {
		return nil, errors.New("events/poll requires a server name in the organization's namespace")
	}
	key := api.MCPServerKey(p.Namespace, server, p.MusterNamespace)
	if !p.Visibility().Sees(key) || !slices.Contains(p.Toolset, "server:"+server) {
		return nil, fmt.Errorf("events/poll requires a server:%s grant", server)
	}
	info, ok := a.registry.GetServerInfo(key)
	if !ok || info.RequiresSessionAuth() {
		return nil, fmt.Errorf("server %q is unavailable to the organization principal", server)
	}
	c, err := a.registry.GetClient(key)
	if err != nil {
		return nil, err
	}
	poller, ok := c.(interface {
		PollEvents(context.Context, string, map[string]any, string) (map[string]any, error)
	})
	if !ok {
		return nil, fmt.Errorf("server %q has no events/poll transport", server)
	}
	return poller.PollEvents(ctx, name, args, cursor)
}
