package aggregator

import (
	"context"
	"maps"

	"github.com/giantswarm/muster/v5/internal/api"
)

const (
	authLoginTool  = "core_auth_login"
	authLogoutTool = "core_auth_logout"
	authStatusTool = "core_auth_status"
)

type authAliasApprovalKey struct{}

// resolveAuthServer chooses the target both for dispatch and for approval.
func (a *AggregatorServer) resolveAuthServer(ctx context.Context, tool string, args map[string]any, selector string) (string, error) {
	if tool == authLoginTool {
		if target, _ := ctx.Value(loginRetryTargetKey{}).(string); target != "" {
			selector = target
			ctx = api.WithExactMCPServerKeys(ctx)
		}
	}
	if exact, _ := args[api.ExactAuthServerArg].(bool); exact {
		ctx = api.WithExactMCPServerKeys(ctx)
	}
	if tool == authLogoutTool && (api.UsesExactMCPServerKeys(ctx) || api.IsTenantMCPServerKey(selector)) {
		return selector, nil
	}
	key, err := a.ResolveMCPServerSelector(api.WithServerSelectorRefresh(ctx), selector)
	if api.IsNotFound(err) && tool != authStatusTool {
		// Login can report why a definition is not ready. Logout can still
		// revoke a visible local key outside the toolset.
		return selector, nil
	}
	return key, err
}

// bindAuthApproval records the key the person is asked to approve. Dispatch
// uses the approved arguments, so it cannot resolve the selector a second
// time, even if a connector changes while the approval is being consumed.
func (a *AggregatorServer) bindAuthApproval(ctx context.Context, tool string, args map[string]any) (map[string]any, error) {
	switch tool {
	case authLoginTool, authLogoutTool, authStatusTool:
	default:
		return args, nil
	}
	selector, _ := args[resourceServerArg].(string)
	// A namespaced key is already pinned. Keep its original arguments so
	// an approval issued by an older replica can still be consumed.
	if selector == "" || api.IsTenantMCPServerKey(selector) {
		return args, nil
	}
	key, err := a.resolveAuthServer(ctx, tool, args, selector)
	if err != nil {
		return nil, err
	}
	if key == selector {
		return args, nil
	}
	bound := maps.Clone(args)
	bound[resourceServerArg] = key
	return bound, nil
}

// pinApprovedAuthServer preserves the exact meaning of a local key in old
// approvals without changing the arguments used to find those approvals.
func pinApprovedAuthServer(target api.ApprovalTarget, args map[string]any) {
	if target.Kind != api.ApprovalTargetCore {
		return
	}
	switch target.Name {
	case authLoginTool, authLogoutTool, authStatusTool:
		if server, _ := args[resourceServerArg].(string); server != "" && !api.IsTenantMCPServerKey(server) {
			args[api.ExactAuthServerArg] = true
		}
	}
}
