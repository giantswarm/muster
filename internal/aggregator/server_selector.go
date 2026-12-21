package aggregator

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/giantswarm/muster/v5/internal/api"
	oauthstore "github.com/giantswarm/muster/v5/internal/oauth/store"
)

type selectorViewKey struct{}

type selectorView struct {
	caps       map[string]*oauthstore.Capabilities
	connecting []string
}

// selectorSessionView gives the listed tools and pending candidates the
// same view of a session, even if a connect finishes during resolution.
func (a *AggregatorServer) selectorSessionView(ctx context.Context, sessionID string) selectorView {
	if load, ok := ctx.Value(selectorViewKey{}).(func() selectorView); ok {
		return load()
	}
	// A connection publishes capabilities before removing itself from the
	// connecting set. Read the set first so neither view can miss it.
	connecting := a.connects.servers(sessionID)
	caps := sessionCapabilities(ctx, a.capabilityStore, sessionID)
	a.dropRefusedEntries(ctx, caps)
	return selectorView{caps: caps, connecting: connecting}
}

// ResolveMCPServerSelector resolves a person-facing argument within the
// caller's visibility and the toolsets bounding the request.
func (a *AggregatorServer) ResolveMCPServerSelector(ctx context.Context, selector string) (string, error) {
	keys, err := a.serverSelectorCandidates(ctx, selector)
	if err != nil {
		return "", err
	}
	view := api.CallerVisibility(ctx)
	keys = slices.DeleteFunc(keys, func(key string) bool { return !view.Sees(key) })
	if len(keys) == 0 {
		return "", api.NewMCPServerNotFoundError(selector)
	}

	sessionID := getSessionIDFromContext(ctx)
	snapshot := api.WithCatalogueSnapshot(ctx)
	load := sync.OnceValue(func() selectorView { return a.selectorSessionView(snapshot, sessionID) })
	scoped := context.WithValue(snapshot, selectorViewKey{}, load)
	shows, isScoped := api.ToolsetShows(scoped)
	matches := matchingSelectorKeys(keys, shows)
	// Every same-name candidate can change the decision when relisted,
	// including candidates whose cached tools already make it ambiguous.
	if isScoped && api.AllowsServerSelectorRefresh(ctx) &&
		!api.IsTenantMCPServerKey(selector) && !api.UsesExactMCPServerKeys(ctx) {
		caps := load().caps
		candidates := make(map[string]*oauthstore.Capabilities, len(keys))
		for _, key := range keys {
			if caps[key] != nil {
				candidates[key] = caps[key]
			}
		}
		if a.freshenSessionView(ctx, sessionID, candidates, a.startReadyWait()) {
			for key, entry := range candidates {
				if info, ok := a.registry.GetServerInfo(key); ok && !info.IsDown() && info.selectorListingStale(entry.ListedAt) {
					if len(matches) != 0 {
						return "", fmt.Errorf("cannot resolve server %q: %w", selector, api.ErrMCPServerSelectorUnavailable)
					}
					return "", api.NewMCPServerNotFoundError(selector)
				}
			}
			maps.Copy(caps, candidates)
			shows, _ = api.ToolsetShows(scoped)
			matches = matchingSelectorKeys(keys, shows)
		}
	}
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

func matchingSelectorKeys(keys []string, shows func(string) bool) []string {
	return slices.DeleteFunc(slices.Clone(keys), func(key string) bool { return !shows(key) })
}

// serverSelectorCandidates checks for a local definition before considering
// aliases. An exact key occupies the name even when it cannot be shown.
func (a *AggregatorServer) serverSelectorCandidates(ctx context.Context, selector string) ([]string, error) {
	var namespaces []string
	if !api.UsesExactMCPServerKeys(ctx) && !api.IsTenantMCPServerKey(selector) {
		namespaces = api.PlatformNamespaces()
	}
	exact, keys := a.registry.registeredSelectorKeys(selector, namespaces)
	if exact {
		return []string{selector}, nil
	}
	manager := api.GetMCPServerManager()
	if len(namespaces) == 0 || manager == nil {
		return keys, nil
	}

	definitions, err := manager.ListMCPServers(ctx)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve server %q: %w", selector, api.ErrMCPServerSelectorUnavailable)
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

func (r *ServerRegistry) registeredSelectorKeys(selector string, namespaces []string) (bool, []string) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, exact := r.servers[selector]
	var keys []string
	for _, ns := range namespaces {
		key := api.MCPServerKey(ns, selector, "")
		if _, exists := r.servers[key]; exists {
			keys = append(keys, key)
		}
	}
	return exact, keys
}
