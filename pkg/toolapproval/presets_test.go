package toolapproval

import (
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

func TestExpandApprovalPreset(t *testing.T) {
	yes, no := true, false
	tools := []mcp.Tool{
		{Name: "get_issue", Annotations: mcp.ToolAnnotation{ReadOnlyHint: &yes}},
		{Name: "merge_pull_request", Annotations: mcp.ToolAnnotation{ReadOnlyHint: &no}},
		{Name: "unannotated"},
	}

	t.Run("recommended asks for every tool not annotated read-only", func(t *testing.T) {
		got, err := ExpandApprovalPreset(ApprovalPresetRecommended, tools)
		require.NoError(t, err)
		assert.Equal(t, &musterv1alpha1.MCPServerApproval{Rule: ApprovalAsk, Tools: map[string]string{
			"get_issue":          ApprovalAllow,
			"merge_pull_request": ApprovalAsk,
			"unannotated":        ApprovalAsk,
		}}, got)
	})
	t.Run("allow-all", func(t *testing.T) {
		got, err := ExpandApprovalPreset(ApprovalPresetAllowAll, tools)
		require.NoError(t, err)
		assert.Equal(t, &musterv1alpha1.MCPServerApproval{Rule: ApprovalAllow, Tools: map[string]string{
			"get_issue": ApprovalAllow, "merge_pull_request": ApprovalAllow, "unannotated": ApprovalAllow,
		}}, got)
	})
	t.Run("ask-all", func(t *testing.T) {
		got, err := ExpandApprovalPreset(ApprovalPresetAskAll, tools)
		require.NoError(t, err)
		assert.Equal(t, &musterv1alpha1.MCPServerApproval{Rule: ApprovalAsk, Tools: map[string]string{
			"get_issue": ApprovalAsk, "merge_pull_request": ApprovalAsk, "unannotated": ApprovalAsk,
		}}, got)
	})
	t.Run("a server without tools gets the rule alone", func(t *testing.T) {
		got, err := ExpandApprovalPreset(ApprovalPresetRecommended, nil)
		require.NoError(t, err)
		assert.Equal(t, &musterv1alpha1.MCPServerApproval{Rule: ApprovalAsk}, got)
	})
	t.Run("an unknown preset lists the three", func(t *testing.T) {
		_, err := ExpandApprovalPreset("Recommended", tools)
		require.Error(t, err)
		for _, p := range ApprovalPresets() {
			assert.Contains(t, err.Error(), p)
		}
	})
}
