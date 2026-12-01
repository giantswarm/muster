package approval

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
)

func approvalToolContext(ctx context.Context, person api.SignInIdentity, workload string) context.Context {
	return api.ContextWithApprovalWorkloadToken(api.WithSignInIdentity(ctx, person), workload)
}

func TestApprovalToolsAnnotations(t *testing.T) {
	tools := (&DecisionAPI{}).GetTools()
	require.Len(t, tools, 2)
	for _, tool := range tools {
		require.NotNil(t, tool.Annotations)
		require.NotNil(t, tool.Annotations.ReadOnlyHint)
		require.NotNil(t, tool.Annotations.DestructiveHint)
		require.NotNil(t, tool.Annotations.IdempotentHint)
		require.NotNil(t, tool.Annotations.OpenWorldHint)
		require.Equal(t, tool.Name == api.ApprovalGet, *tool.Annotations.ReadOnlyHint)
		require.Equal(t, tool.Name == api.ApprovalDecide, *tool.Annotations.DestructiveHint)
		require.True(t, *tool.Annotations.IdempotentHint)
		require.False(t, *tool.Annotations.OpenWorldHint)
	}
}

func TestApprovalToolsValidateOperationWithoutDeciding(t *testing.T) {
	for _, testCase := range []struct {
		name   string
		mutate func(map[string]any)
		code   string
	}{
		{"missing ID", func(arguments map[string]any) { delete(arguments, "id") }, apiErrBadRequest},
		{"oversized ID", func(arguments map[string]any) { arguments["id"] = strings.Repeat("a", 257) }, apiErrBadRequest},
		{"unknown ID", func(arguments map[string]any) { arguments["id"] = "unknown" }, apiErrNotFound},
		{"invalid decision", func(arguments map[string]any) { arguments["decision"] = "yes" }, apiErrBadRequest},
		{"changed digest", func(arguments map[string]any) { arguments["digest"] = "different" }, apiErrChanged},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			rig := newDecisionRig(t)
			pending := rig.create(t, map[string]any{"pr": 1})
			arguments := map[string]any{"id": pending.ID, "decision": "approve", "digest": DisplayDigest(pending, rig.api.Installation)}
			testCase.mutate(arguments)
			result, err := rig.api.ExecuteTool(approvalToolContext(t.Context(), alice, portalWorkload), api.ApprovalDecide, arguments)
			require.NoError(t, err)
			require.True(t, result.IsError)
			require.Equal(t, testCase.code, approvalToolBody(t, result)["refusal"].(map[string]any)["error"])
			stored, err := rig.store.Get(t.Context(), pending.ID)
			require.NoError(t, err)
			require.Equal(t, api.ApprovalStatusPending, stored.Status)
			require.Empty(t, rig.decided)
		})
	}
}

func TestApprovalToolDecline(t *testing.T) {
	rig := newDecisionRig(t)
	pending := rig.create(t, map[string]any{"pr": 1})
	result, err := rig.api.ExecuteTool(approvalToolContext(t.Context(), alice, portalWorkload), api.ApprovalDecide,
		map[string]any{"id": pending.ID, "decision": "decline", "digest": DisplayDigest(pending, rig.api.Installation)})
	require.NoError(t, err)
	require.False(t, result.IsError)
	require.Equal(t, api.ApprovalStatusDeclined, approvalToolBody(t, result)["status"])
	stored, err := rig.store.Get(t.Context(), pending.ID)
	require.NoError(t, err)
	require.Equal(t, api.ApprovalStatusDeclined, stored.Status)
	require.Equal(t, []string{pending.ID}, rig.decided)
}

func approvalToolBody(t *testing.T, result *api.CallToolResult) map[string]any {
	t.Helper()
	encoded, err := json.Marshal(result.StructuredContent)
	require.NoError(t, err)
	var body map[string]any
	require.NoError(t, json.Unmarshal(encoded, &body))
	return body
}

func TestApprovalToolsDecisionUsesHTTPChecksAndSingleUse(t *testing.T) {
	rig := newDecisionRig(t)
	pending := rig.create(t, map[string]any{"pr": 1})
	ctx := approvalToolContext(t.Context(), alice, portalWorkload)
	result, err := rig.api.ExecuteTool(ctx, api.ApprovalGet, map[string]any{"id": pending.ID})
	require.NoError(t, err)
	require.False(t, result.IsError)
	view := approvalToolBody(t, result)["view"].(map[string]any)
	arguments := map[string]any{"id": pending.ID, "decision": "approve", "digest": view["digest"]}
	result, err = rig.api.ExecuteTool(ctx, api.ApprovalDecide, arguments)
	require.NoError(t, err)
	require.False(t, result.IsError)
	require.Equal(t, api.ApprovalStatusApproved, approvalToolBody(t, result)["status"])
	require.Equal(t, []string{pending.ID}, rig.decided)
	result, err = rig.api.ExecuteTool(ctx, api.ApprovalDecide, arguments)
	require.NoError(t, err)
	require.True(t, result.IsError)
	refusal := approvalToolBody(t, result)["refusal"].(map[string]any)
	require.Equal(t, apiErrDecided, refusal["error"])
	require.Equal(t, api.ApprovalStatusApproved, refusal["decided"])
	require.Len(t, rig.decided, 1)
}

func TestApprovalToolsRefuseWithoutMutation(t *testing.T) {
	cases := []struct {
		name      string
		configure func(*decisionRig, context.Context) context.Context
		code      string
	}{
		{"missing proof", func(_ *decisionRig, ctx context.Context) context.Context {
			return api.ContextWithApprovalWorkloadToken(ctx, "")
		}, apiErrWorkload},
		{"wrong workload", func(_ *decisionRig, ctx context.Context) context.Context {
			return api.ContextWithApprovalWorkloadToken(ctx, otherWorkload)
		}, apiErrWorkload},
		{"review unavailable", func(_ *decisionRig, ctx context.Context) context.Context {
			return api.ContextWithApprovalWorkloadToken(ctx, brokenWorkload)
		}, apiErrUnavailable},
		{"foreign person", func(_ *decisionRig, ctx context.Context) context.Context { return api.WithSignInIdentity(ctx, bob) }, apiErrForeign},
		{"missing person", func(_ *decisionRig, ctx context.Context) context.Context {
			return api.WithSignInIdentity(ctx, api.SignInIdentity{})
		}, apiErrForeign},
		{"untrusted client", func(rig *decisionRig, ctx context.Context) context.Context { rig.client = "cli"; return ctx }, apiErrClient},
		{"agent credential", func(rig *decisionRig, ctx context.Context) context.Context { rig.agent = "actor JWT"; return ctx }, apiErrActingParty},
		{"organization principal", func(_ *decisionRig, ctx context.Context) context.Context {
			return api.WithOrganizationPrincipal(ctx, api.OrganizationPrincipal{ClientID: portalClient})
		}, apiErrActingParty},
		{"principal session", func(_ *decisionRig, ctx context.Context) context.Context {
			return api.WithSessionID(ctx, api.OrganizationPrincipal{ClientID: portalClient}.SessionID())
		}, apiErrActingParty},
		{"expired", func(rig *decisionRig, ctx context.Context) context.Context {
			rig.now = time.Now().Add(time.Hour)
			return ctx
		}, apiErrExpired},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			rig := newDecisionRig(t)
			pending := rig.create(t, map[string]any{"pr": 1})
			ctx := approvalToolContext(t.Context(), alice, portalWorkload)
			ctx = testCase.configure(rig, ctx)
			result, err := rig.api.ExecuteTool(ctx, api.ApprovalDecide, map[string]any{"id": pending.ID, "decision": "approve", "digest": DisplayDigest(pending, rig.api.Installation), "workloadToken": portalWorkload})
			require.NoError(t, err)
			require.True(t, result.IsError)
			refusal := approvalToolBody(t, result)["refusal"].(map[string]any)
			require.Equal(t, testCase.code, refusal["error"])
			stored, err := rig.store.Get(t.Context(), pending.ID)
			require.NoError(t, err)
			require.Equal(t, api.ApprovalStatusPending, stored.Status)
			require.Empty(t, rig.decided)
		})
	}
}
