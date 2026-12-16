package aggregator

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/giantswarm/muster/v5/internal/api"
)

// ResolveMCPServerSelector resolves a person-facing argument within the
// caller's visibility and the toolsets bounding the request.
func (a *AggregatorServer) ResolveMCPServerSelector(ctx context.Context, selector string) (string, error) {
	candidates, err := a.serverSelectorCandidates(ctx, selector)
	if err != nil {
		return "", err
	}
	if len(candidates) == 0 {
		return "", api.NewMCPServerNotFoundError(selector)
	}
	view := api.CallerVisibility(ctx)
	// Scope resolution can build the caller's tool catalogue. Only do it
	// when there is a registered key the caller may see.
	shows := sync.OnceValue(func() func(string) bool {
		shows, _ := api.ToolsetShows(ctx)
		return shows
	})
	matches := slices.DeleteFunc(candidates, func(key string) bool {
		return !view.Sees(key) || !shows()(key)
	})
	switch len(matches) {
	case 0:
		return "", api.NewMCPServerNotFoundError(selector)
	case 1:
		return matches[0], nil
	default:
		slices.Sort(matches)
		return "", fmt.Errorf("server %q is ambiguous; use one of these server keys: %s", selector, strings.Join(matches, ", "))
	}
}

// serverSelectorCandidates considers served definitions during fallback
// because a same-name server may be between connections or shadowed by
// another candidate. An existing exact key wins before visibility is checked.
func (a *AggregatorServer) serverSelectorCandidates(ctx context.Context, selector string) ([]string, error) {
	var namespaces []string
	if !api.UsesExactMCPServerKeys(ctx) && !api.IsTenantMCPServerKey(selector) {
		namespaces = api.PlatformNamespaces()
	}
	keys := a.registry.registeredSelectorKeys(selector, namespaces)
	manager := api.GetMCPServerManager()
	if len(namespaces) == 0 || slices.Contains(keys, selector) || manager == nil {
		return keys, nil
	}

	definitions, err := manager.ListMCPServers(ctx)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve server %q: unable to list MCP server definitions", selector)
	}
	for _, definition := range definitions {
		key := definition.ServerKey()
		if key == selector {
			return []string{selector}, nil
		}
		ns, name := api.SplitMCPServerKey(key)
		if name == selector && slices.Contains(namespaces, ns) && !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	return keys, nil
}

func (r *ServerRegistry) registeredSelectorKeys(selector string, namespaces []string) []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if _, exists := r.servers[selector]; exists {
		return []string{selector}
	}
	var keys []string
	for _, ns := range namespaces {
		key := api.MCPServerKey(ns, selector, "")
		if _, exists := r.servers[key]; exists {
			keys = append(keys, key)
		}
	}
	return keys
}
