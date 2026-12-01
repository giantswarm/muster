package approval

import (
	"context"
	"fmt"
	"net/http"

	"github.com/giantswarm/muster/v5/internal/api"
)

func (d *DecisionAPI) GetTools() []api.ToolMetadata {
	id := api.ArgMetadata{Name: "id", Type: api.ArgTypeString, Required: true, Description: "The pending approval's identifier."}
	return []api.ToolMetadata{
		{Name: api.ApprovalGet, Description: "Read your approval request through a trusted human UI client. Requires the client's current projected ServiceAccount token.", Annotations: api.ReadOnlyAnnotations(), Args: []api.ArgMetadata{id}},
		{Name: api.ApprovalDecide, Description: "Submit your decision on the exact approval shown by a trusted human UI. Agent credentials cannot decide.", Annotations: api.WriteAnnotations(true, true), Args: []api.ArgMetadata{
			id,
			{Name: "decision", Type: api.ArgTypeString, Required: true, Description: "approve or decline", Schema: map[string]any{"enum": []string{"approve", "decline"}}},
			{Name: "digest", Type: api.ArgTypeString, Required: true, Description: "The digest returned by approval_get for the view the person saw."},
		}},
	}
}

func (d *DecisionAPI) ExecuteTool(ctx context.Context, name string, arguments map[string]any) (*api.CallToolResult, error) {
	if name != api.ApprovalGet && name != api.ApprovalDecide {
		return nil, fmt.Errorf("unknown approval tool %q", name)
	}
	id, _ := arguments["id"].(string)
	caller, refusal := d.authorize(ctx, api.ApprovalWorkloadTokenFromContext(ctx))
	if refusal != nil {
		return approvalRefusalResult(ctx, id, name, refusal), nil
	}
	if id == "" || len(id) > 256 {
		return approvalRefusalResult(ctx, id, name, decisionRefusal(caller, http.StatusBadRequest, apiErrBadRequest, "invalid id", "id must identify one approval and be at most 256 bytes.")), nil
	}
	if name == api.ApprovalGet {
		request, _, refusal := d.loadApproval(ctx, caller, id)
		if refusal != nil {
			return approvalRefusalResult(ctx, id, name, refusal), nil
		}
		return approvalResult(map[string]any{"view": d.view(request)}, false), nil
	}
	decision, _ := arguments["decision"].(string)
	digest, _ := arguments["digest"].(string)
	status, refusal := d.decideApproval(ctx, caller, id, decision, digest)
	if refusal != nil {
		return approvalRefusalResult(ctx, id, name, refusal), nil
	}
	return approvalResult(map[string]any{"status": status}, false), nil
}

func approvalResult(body map[string]any, isError bool) *api.CallToolResult {
	return &api.CallToolResult{Content: []any{body}, StructuredContent: body, IsError: isError}
}

func approvalRefusalResult(ctx context.Context, id, kind string, refusal *callerRefusal) *api.CallToolResult {
	recordRefusal(ctx, id, kind, refusal)
	body := map[string]any{"status": refusal.status, "error": refusal.code, "message": refusal.message}
	if refusal.decided != "" {
		body["decided"] = refusal.decided
	}
	return approvalResult(map[string]any{"refusal": body}, true)
}
