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
	view := api.CallerVisibility(ctx)
	sessionID := getSessionIDFromContext(ctx)
	snapshot := api.WithCatalogueSnapshot(ctx)
	load := sync.OnceValue(func() selectorView { return a.selectorSessionView(snapshot, sessionID) })
	scoped := context.WithValue(snapshot, selectorViewKey{}, load)
	// Scope resolution can build the caller's tool catalogue. Only do it
	// for a matching key the caller may see.
	shows := sync.OnceValue(func() func(string) bool {
		shows, _ := api.ToolsetShows(scoped)
		return shows
	})
	namespaceCandidates := map[string]struct{}{}
	matches, err := a.serverSelectorCandidates(ctx, selector, func(key string) bool {
		if !view.Sees(key) {
			return false
		}
		namespaceCandidates[key] = struct{}{}
		return shows()(key)
	})
	if err != nil {
		return "", err
	}
	// A decisive local key and a known ambiguity need no backend calls.
	// Before selecting a platform key, recheck every stale same-name entry
	// the caller may see. Another connector may now satisfy the toolset.
	if api.AllowsServerSelectorRefresh(ctx) && len(matches) < 2 && len(namespaceCandidates) != 0 &&
		(len(matches) == 0 || matches[0] != selector) {
		caps := load().caps
		candidates := make(map[string]*oauthstore.Capabilities, len(namespaceCandidates))
		for key := range namespaceCandidates {
			if caps[key] != nil {
				candidates[key] = caps[key]
			}
		}
		if a.freshenSessionView(ctx, sessionID, candidates, a.startReadyWait()) {
			for key, entry := range candidates {
				if info, ok := a.registry.GetServerInfo(key); ok && info.PredatesRoll(entry.ListedAt) {
					if len(matches) != 0 {
						return "", fmt.Errorf("cannot resolve server %q: %w", selector, api.ErrMCPServerSelectorUnavailable)
					}
					return "", api.NewMCPServerNotFoundError(selector)
				}
			}
			maps.Copy(caps, candidates)
			refreshed, _ := api.ToolsetShows(scoped)
			matches, err = a.serverSelectorCandidates(ctx, selector, func(key string) bool {
				return view.Sees(key) && refreshed(key)
			})
			if err != nil {
				return "", err
			}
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

// serverSelectorCandidates considers served definitions during fallback
// because a same-name server may be between connections or shadowed by
// another candidate. A visible exact key wins over platform matches.
func (a *AggregatorServer) serverSelectorCandidates(ctx context.Context, selector string, visible func(string) bool) ([]string, error) {
	var namespaces []string
	if !api.UsesExactMCPServerKeys(ctx) && !api.IsTenantMCPServerKey(selector) {
		namespaces = api.PlatformNamespaces()
	}
	exact, keys := a.registry.registeredSelectorKeys(selector, namespaces)
	if exact && visible(selector) {
		return []string{selector}, nil
	}
	keys = slices.DeleteFunc(keys, func(key string) bool { return !visible(key) })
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
		if key == selector && visible(key) {
			return []string{selector}, nil
		}
		ns, name := api.SplitMCPServerKey(key)
		if name == selector && slices.Contains(namespaces, ns) && !slices.Contains(keys, key) && visible(key) {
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
