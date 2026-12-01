package aggregator

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/approval"
)

func TestApprovalToolsOverMCPHTTP(t *testing.T) {
	fixture := newApprovalMCPFixture(t)
	for _, decision := range []string{"approve", "decline"} {
		t.Run(decision, func(t *testing.T) {
			pending := fixture.pending(t)
			session := newLegacySession("agent-"+decision, urlElicitationCapabilities())
			require.NoError(t, fixture.aggregator.mcpServer.RegisterSession(t.Context(), session))
			fixture.aggregator.approvalElicitations.add(pending.ID, session.id, pending.ElicitationID, pending.ExpiresAt)
			view := fixture.call(t, fixture.personBearer, approvalTestWorkload, "core_"+api.ApprovalGet, map[string]any{"id": pending.ID})
			require.False(t, view.IsError)
			body := view.StructuredContent.(map[string]any)["view"].(map[string]any)
			arguments := map[string]any{"id": pending.ID, "decision": decision, "digest": body["digest"]}
			offset := len(fixture.logs.String())
			result := fixture.call(t, fixture.personBearer, approvalTestWorkload, "core_"+api.ApprovalDecide, arguments)
			require.False(t, result.IsError)
			status := api.ApprovalStatusApproved
			if decision == "decline" {
				status = api.ApprovalStatusDeclined
			}
			require.Equal(t, status, result.StructuredContent.(map[string]any)["status"])
			stored, err := fixture.store.Get(t.Context(), pending.ID)
			require.NoError(t, err)
			require.Equal(t, status, stored.Status)
			notification := receive(t, session)
			require.Equal(t, string(mcp.MethodNotificationElicitationComplete), notification.Method)
			require.Equal(t, pending.ElicitationID, notification.Params.AdditionalFields["elicitationId"])
			audit := fixture.logs.String()[offset:]
			require.Contains(t, audit, "[AUDIT] approval_decision")
			require.Contains(t, audit, "subject=alice")
			require.Contains(t, audit, "client="+approvalTestClient)
			result = fixture.call(t, fixture.personBearer, approvalTestWorkload, "core_"+api.ApprovalDecide, arguments)
			require.True(t, result.IsError)
			refusal := result.StructuredContent.(map[string]any)["refusal"].(map[string]any)
			require.Equal(t, "decided", refusal["error"])
			require.Equal(t, status, refusal["decided"])
			require.Empty(t, session.ch)
		})
	}
	require.Zero(t, fixture.downstreamCalls.Load())
	fixture.requireNoCredentialLeaks(t)
}

func TestApprovalMCPRefusesUnauthorizedDecisions(t *testing.T) {
	fixture := newApprovalMCPFixture(t)
	pending := fixture.pending(t)
	for _, testCase := range []struct {
		name, bearer, workload, code, audit string
		status                              int
		mutate                              func(map[string]any)
	}{
		{name: "missing bearer", workload: approvalTestWorkload, status: http.StatusUnauthorized},
		{name: "invalid bearer", bearer: "invalid-approval-access-token", workload: approvalTestWorkload, status: http.StatusUnauthorized},
		{name: "expired bearer", bearer: fixture.accessToken(t, "alice", approvalTestClient, map[string]any{"exp": time.Now().Add(-time.Hour).Unix()}), workload: approvalTestWorkload, status: http.StatusUnauthorized},
		{name: "wrong audience", bearer: fixture.accessToken(t, "alice", approvalTestClient, map[string]any{"aud": "https://other.example.com/mcp"}), workload: approvalTestWorkload, status: http.StatusUnauthorized},
		{name: "foreign requester", bearer: fixture.accessToken(t, "bob", approvalTestClient, nil), workload: approvalTestWorkload, code: "foreign", audit: "reason=" + approval.ReasonForeign},
		{name: "untrusted OAuth client", bearer: fixture.accessToken(t, "alice", "other-client", nil), workload: approvalTestWorkload, code: "untrusted_client", audit: "reason=" + approval.ReasonUntrustedClient},
		{name: "missing workload", bearer: fixture.personBearer, code: "untrusted_workload", audit: "reason=" + approval.ReasonUntrustedWorkload,
			mutate: func(arguments map[string]any) { arguments["workloadToken"] = approvalTestWorkload }},
		{name: "invalid workload", bearer: fixture.personBearer, workload: "invalid-workload-token", code: "untrusted_workload", audit: "reason=" + approval.ReasonUntrustedWorkload},
		{name: "workload without decide permission", bearer: fixture.personBearer, workload: approvalTestDeniedWorkload, code: "untrusted_workload", audit: "reason=" + approval.ReasonUntrustedWorkload},
		{name: "changed digest", bearer: fixture.personBearer, workload: approvalTestWorkload, code: "changed", audit: "reason=" + approval.ReasonChanged,
			mutate: func(arguments map[string]any) { arguments["digest"] = "different" }},
		{name: "delegated agent", bearer: fixture.accessToken(t, "alice", approvalTestClient, map[string]any{
			"act": map[string]any{"iss": approvalTestActorIssuer, "sub": "actor/reviewer"}, "scope": "tool:core_approval_decide",
		}), workload: approvalTestWorkload, audit: "action=call_refused"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			arguments := map[string]any{"id": pending.ID, "decision": "approve", "digest": approval.DisplayDigest(pending, "")}
			if testCase.mutate != nil {
				testCase.mutate(arguments)
			}
			offset := len(fixture.logs.String())
			response := fixture.request(t, testCase.bearer, testCase.workload, "call_tool", map[string]any{"name": "core_" + api.ApprovalDecide, "arguments": arguments})
			if testCase.status != 0 {
				require.Equal(t, testCase.status, response.status)
				require.Contains(t, response.headers.Get("WWW-Authenticate"), "Bearer")
				require.Contains(t, response.headers.Get("WWW-Authenticate"), "resource_metadata=")
			} else {
				require.Equal(t, http.StatusOK, response.status)
				result := response.result(t)
				require.True(t, result.IsError)
				if testCase.code != "" {
					refusal := result.StructuredContent.(map[string]any)["refusal"].(map[string]any)
					require.Equal(t, testCase.code, refusal["error"])
				} else {
					require.Contains(t, string(response.body), "tool not found")
				}
			}
			if testCase.audit != "" {
				audit := fixture.logs.String()[offset:]
				require.Contains(t, audit, testCase.audit)
				require.Contains(t, audit, "[AUDIT]")
			}
			stored, err := fixture.store.Get(t.Context(), pending.ID)
			require.NoError(t, err)
			require.Equal(t, api.ApprovalStatusPending, stored.Status)
		})
	}
	require.Zero(t, fixture.downstreamCalls.Load())
	fixture.requireNoCredentialLeaks(t)
}

func TestApprovalMCPDiscoveryAndDownstreamCredentials(t *testing.T) {
	fixture := newApprovalMCPFixture(t)
	for _, name := range []string{"core_" + api.ApprovalGet, "core_" + api.ApprovalDecide} {
		result := fixture.call(t, fixture.personBearer, approvalTestWorkload, "describe_tool", map[string]any{"name": name})
		require.False(t, result.IsError)
		encoded, err := json.Marshal(result)
		require.NoError(t, err)
		require.Contains(t, string(encoded), name)
		require.NotContains(t, string(encoded), fixture.personBearer)
		require.NotContains(t, string(encoded), approvalTestWorkload)
	}
	for _, workload := range []string{approvalTestWorkload, ""} {
		result := fixture.call(t, fixture.personBearer, workload, "x_backend_read", map[string]any{})
		require.False(t, result.IsError)
	}
	require.EqualValues(t, 2, fixture.downstreamCalls.Load())
	require.NotContains(t, fixture.downstreamRequests.String(), fixture.personBearer)
	require.NotContains(t, fixture.downstreamRequests.String(), approvalTestWorkload)
	require.NotContains(t, fixture.downstreamRequests.String(), api.ApprovalWorkloadHeader)
	fixture.requireNoCredentialLeaks(t)
}
