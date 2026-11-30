package runs

import (
	"context"
	"fmt"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/durable/engine"
	"github.com/giantswarm/muster/v5/internal/durable/triggers"
)

// A dry run believes a tool's readOnlyHint only when muster serves the tool
// itself or the installation's configuration names its server
// (procedures.dryRun.trustedServers): no organization can make a write a
// read by declaring it one.

// trustedSet is the set of the configured trusted server names.
func trustedSet(names []string) map[string]bool {
	set := make(map[string]bool, len(names))
	for _, name := range names {
		if name != "" {
			set[name] = true
		}
	}
	return set
}

// trusts reports whether a dry run believes the readOnlyHint of tool, a tool
// of server.
func (c *Controller) trusts(server string, tool api.ServerTool) bool {
	return tool.Builtin || c.trustedServers[server]
}

// trustsRef resolves ref, a definition's <MCPServer>.<tool>, in namespace ns
// and reports whether a dry run believes its readOnlyHint.
func (c *Controller) trustsRef(ctx context.Context, ns, ref string) bool {
	server, name := splitTool(ref)
	tool, ok := c.cfg.Tools.Resolve(ctx, ns, server, name)
	return ok && c.trusts(server, tool)
}

// holdReason says why a dry run holds a call of a tool rather than make it.
func holdReason(listed, readOnly, trusted bool) string {
	switch {
	case !listed:
		return engine.HeldNotListed
	case readOnly && !trusted:
		return engine.HeldHintNotTrusted
	default:
		return engine.HeldNotReadOnly
	}
}

// notReadOnly refuses ref as a source: it does not declare itself read-only.
func notReadOnly(ref string) error {
	return &triggers.SourceRefusedError{
		Reason:  triggers.ReasonNotReadOnly,
		Tool:    ref,
		Message: fmt.Sprintf("%s: readOnlyHint is false", ref),
	}
}

// checkSource refuses a source tool of namespace ns that is served but not
// annotated read-only, and, when requireTrusted is set (a dry run's source),
// one whose readOnlyHint a dry run does not believe. An unserved tool passes:
// its read fails as unavailable.
func (c *Controller) checkSource(ctx context.Context, ns, ref string, requireTrusted bool) error {
	if ref == "" {
		return nil
	}
	server, name := splitTool(ref)
	tool, listed := c.cfg.Tools.Resolve(ctx, ns, server, name)
	if !listed {
		return nil
	}
	if !tool.ReadOnly {
		return notReadOnly(ref)
	}
	if requireTrusted && !c.trusts(server, tool) {
		return &triggers.SourceRefusedError{
			Reason:  triggers.ReasonHintNotTrusted,
			Tool:    ref,
			Message: fmt.Sprintf("%s: server %s is not in procedures.dryRun.trustedServers", ref, server),
		}
	}
	return nil
}
