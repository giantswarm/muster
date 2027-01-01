package aggregator

import (
	"context"
	"strings"

	"github.com/giantswarm/muster/v5/internal/api"
)

// stepApproval resolves the effective approval of one step's tool for the
// caller; a tool muster cannot resolve counts as asking (unresolvedStep).
//
// Which server a name runs on is known per replica: a family's names enter
// the routing index only with a listing the replica answered, and the
// session's own tools are known only once the session is connected. A replica
// that started since, or that the session never reached, would ask a person
// about a run another replica starts unasked. So a name this replica cannot
// resolve, in the name space of a server, is resolved as a call of the tool
// resolves it (CallToolInternal): after the connects in flight to the servers
// that could own it, from the session's view, and at last by connecting the
// session to them.
func (a *AggregatorServer) stepApproval(ctx context.Context, tool string, args map[string]any, plan *workflowPlan, depth int) (api.ToolApproval, error) {
	effective, err := a.knownStepApproval(ctx, tool, args, plan, depth)
	if err != nil || effective != unresolvedStep {
		return effective, err
	}
	sessionID, sub, written := getSessionIDFromContext(ctx), getUserSubjectFromContext(ctx), writtenArgs(args)
	if sessionID == "" || len(a.registry.ServersInNameSpaceOf(tool, written)) == 0 {
		return unresolvedStep, nil
	}
	a.awaitToolOwnersBootstrap(ctx, sessionID, tool, written, plan.wait)
	// Assembling the session's view records the names it holds.
	a.GetToolsForSession(ctx, sessionID, plan.wait)
	effective, err = a.knownStepApproval(ctx, tool, args, plan, depth)
	if err != nil || effective != unresolvedStep {
		return effective, err
	}
	if a.connectToolOwnersOnCall(ctx, sessionID, sub, tool, written, plan.wait) == 0 {
		return unresolvedStep, nil
	}
	a.GetToolsForSession(ctx, sessionID, plan.wait)
	return a.knownStepApproval(ctx, tool, args, plan, depth)
}

// writtenArgs are a step's arguments whose value the definition writes: one
// the run fills in from a template names no instance yet, so every member of
// the family could own the step's tool.
func writtenArgs(args map[string]any) map[string]any {
	written := make(map[string]any, len(args))
	for key, value := range args {
		if text, ok := value.(string); ok && strings.Contains(text, "{{") {
			continue
		}
		written[key] = value
	}
	return written
}
