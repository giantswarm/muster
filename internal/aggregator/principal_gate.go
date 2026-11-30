package aggregator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/toolset"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// An organization principal (api.OrganizationPrincipal) is a machine subject:
// it sees the servers of its organization's namespace (api.CallerVisibility),
// every call made as it is bounded by its toolset, and muster refuses it
// whatever needs a person. This file holds the last two. Every call made as
// the principal goes through CallToolInternal, whether the principal named the
// tool through call_tool or a workflow step, or a run of muster's, called it.

// principalCoreTools are the core tools an organization principal may call
// within its toolset: muster reads and operations on the organization's runs.
// Newly registered core tools require an explicit decision here.
var principalCoreTools = map[string]bool{
	"core_config_get":                true,
	"core_config_get_aggregator":     true,
	"core_" + api.ProcedureRunStart:  true,
	"core_" + api.ProcedureRunCancel: true,
	"core_" + api.ProcedureRunGet:    true,
	"core_" + api.ProcedureRunList:   true,
	"core_events":                    true,
	"core_mcpserver_get":             true,
	"core_mcpserver_list":            true,
	"core_mcpserver_validate":        true,
	"core_service_list":              true,
	"core_service_status":            true,
	"core_workflow_available":        true,
	"core_workflow_execution_get":    true,
	"core_workflow_execution_list":   true,
	"core_workflow_get":              true,
	"core_workflow_list":             true,
	"core_workflow_validate":         true,
}

// principalCoreRefusal returns why the principal may not call the core tool,
// nil for an allowed core tool or a downstream tool.
func principalCoreRefusal(p api.OrganizationPrincipal, toolName string) error {
	if !strings.HasPrefix(toolName, "core_") || principalCoreTools[toolName] {
		return nil
	}
	what := "changes muster's own configuration"
	if toolName == "core_"+api.ProcedureRunSignal {
		what = "delivers a signal on behalf of the caller"
	}
	if strings.HasPrefix(toolName, "core_auth_") {
		what = "signs a person in or out"
	}
	return fmt.Errorf("tool %q %s, which needs a person: %s, the principal of organization %s, is no person", toolName, what, p.Subject(), p.Organization)
}

// principalServerRefusal returns why the principal may not use a server, nil
// for a server muster reaches with no caller's identity or with the
// principal's token at a platform-approved URL. Any other server that
// uses per-session authentication is reached as a person: with the caller's
// own token (forwardToken, forwardIdentity, tokenExchange), a person's App
// grants (providerApps) or a person's sign-in. The principal has none of them.
func principalServerRefusal(p api.OrganizationPrincipal, info *ServerInfo) error {
	if ShouldUsePrincipalToken(info) {
		return principalAudienceRefusal(info)
	}
	if info == nil || !info.RequiresSessionAuth() {
		return nil
	}
	auth := info.AuthConfig
	var how string
	switch {
	case auth.ReceivesProviderApps():
		how = "receives a person's App grants (providerApps)"
	case ShouldUseTokenExchange(info):
		how = "is reached with the caller's own token, exchanged (tokenExchange)"
	case auth.ForwardToken || auth.ForwardsIdentity():
		how = "is reached with the caller's own token (forwardToken or forwardIdentity)"
	default:
		how = "needs a person's sign-in"
	}
	return fmt.Errorf("server %s %s, which needs a person: %s, the principal of organization %s, is no person", info.Name, how, p.Subject(), p.Organization)
}

// refuseForPrincipal returns why a call made as the principal may not run,
// nil when it may: an *api.OrganizationPrincipalCallRefusal for a core tool or
// a server of its namespace that needs a person, or a tool outside its
// toolset; or, in place of the toolset's refusal, the error that the tool's
// principal-only server is unavailable (principalServerUnavailable), which is
// no refusal: the same call can run once muster connects the server. A server
// the principal does not see is left to the dispatch, which answers as for a
// missing one. Either is audited.
func (a *AggregatorServer) refuseForPrincipal(ctx context.Context, p api.OrganizationPrincipal, toolName string, args map[string]any) error {
	err := a.principalCallRefusal(ctx, p, toolName, args)
	if err == nil {
		return nil
	}
	logging.Audit(logging.AuditEvent{
		Action:  "organization_principal_call",
		Outcome: "failure",
		Subject: p.Subject(),
		Target:  toolName,
		Details: fmt.Sprintf("organization=%s namespace=%s", p.Organization, p.Namespace),
		Error:   err.Error(),
	})
	return err
}

// principalCallRefusal is refuseForPrincipal's decision, unaudited: a person
// is needed or the destination is forbidden first, then the toolset.
func (a *AggregatorServer) principalCallRefusal(ctx context.Context, p api.OrganizationPrincipal, toolName string, args map[string]any) error {
	refuse := func(kind string, err error) *api.OrganizationPrincipalCallRefusal {
		return &api.OrganizationPrincipalCallRefusal{Tool: toolName, Reason: err.Error(), Kind: kind}
	}
	if err := principalCoreRefusal(p, toolName); err != nil {
		return refuse(api.OrganizationPrincipalCallNeedsPerson, err)
	}
	if owner, ok := a.registry.DeclaredOwnerOf(toolName, args); ok && p.Visibility().Sees(owner) {
		if info, found := a.registry.GetServerInfo(owner); found {
			if err := principalServerRefusal(p, info); err != nil {
				if errors.Is(err, api.ErrPrincipalAudienceNotAllowed) {
					return refuse(api.OrganizationPrincipalCallAudienceNotAllowed, err)
				}
				return refuse(api.OrganizationPrincipalCallNeedsPerson, err)
			}
		}
	}
	gate := api.GetToolsetGate()
	if gate == nil {
		// The toolset cannot be checked, so the call is not inside it.
		return refuse(api.OrganizationPrincipalCallOutsideToolset,
			fmt.Errorf("tool %q: muster cannot check it against the toolset of %s, so it does not run", toolName, p.Subject()))
	}
	if err := gate.RefuseOutsideToolset(ctx, toolName, args); err != nil {
		if unavailable := a.principalServerUnavailable(p, toolName, args); unavailable != nil {
			return unavailable
		}
		return refuse(api.OrganizationPrincipalCallOutsideToolset, err)
	}
	return nil
}

// principalServerUnavailable returns why a call of the principal's that its
// toolset refused cannot run when the toolset could not see the tool at all:
// the tool's declared owner is a principal-only server of its namespace that
// has no connection on the principal's session, because it is down or muster
// could not connect to it and waits for the retry. The toolset resolves
// against the tools muster has listed, so such a server's tools look outside a
// toolset that names it. Every listing connects the principal-only servers the
// principal sees, whatever its toolset (connectPrincipalServers), so a server
// with a connection is one the toolset did see. Nil otherwise.
func (a *AggregatorServer) principalServerUnavailable(p api.OrganizationPrincipal, toolName string, args map[string]any) error {
	if a.connPool == nil {
		return nil
	}
	owner, ok := a.registry.DeclaredOwnerOf(toolName, args)
	if !ok || !p.Visibility().Sees(owner) {
		return nil
	}
	info, found := a.registry.GetServerInfo(owner)
	if !found || !ShouldUsePrincipalToken(info) {
		return nil
	}
	if _, pooled := a.connPool.Get(p.SessionID(), owner); pooled {
		return nil
	}
	why := "muster could not connect to it"
	switch {
	case info.IsDown():
		why = fmt.Sprintf("its service is %s", info.GetStatus())
	case a.ssoTracker != nil:
		if reason := a.ssoTracker.SSOFailureReason(p.Subject(), owner); reason != "" {
			why += ": " + reason
		}
	}
	return fmt.Errorf("server %s is unavailable, so tool %q did not run: %s", owner, toolName, why)
}

// principalTools keeps the tools the principal may call: no core tool that
// needs a person and no tool of a server that needs a person. Its toolset
// narrows the rest in the meta-tools.
func (a *AggregatorServer) principalTools(p api.OrganizationPrincipal, tools []mcp.Tool) []mcp.Tool {
	kept := tools[:0:0]
	for _, tool := range tools {
		if principalCoreRefusal(p, tool.Name) != nil {
			continue
		}
		if origin, ok := toolset.ToolOriginOf(tool); ok && origin.Kind == toolset.OriginKindTool {
			if info, found := a.registry.GetServerInfo(origin.Server); found && principalServerRefusal(p, info) != nil {
				continue
			}
		}
		kept = append(kept, tool)
	}
	return kept
}

// principalAttrs names the organization principal of ctx for the dispatch
// line: its subject is "client:<id>" in full, which the truncated subject
// field cuts off, and its organization and namespace.
func principalAttrs(ctx context.Context) []slog.Attr {
	p, ok := api.OrganizationPrincipalFromContext(ctx)
	if !ok {
		return nil
	}
	return []slog.Attr{
		slog.String("principal", p.Subject()),
		slog.String("organization", p.Organization),
		slog.String("namespace", p.Namespace),
	}
}
