package toolapproval

import (
	"fmt"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"

	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// The values of an MCPServer's spec.approval, as they are written: rule and a
// tool entry take Allow, Ask or Block. They are case-sensitive.
const (
	ApprovalAllow = "Allow"
	ApprovalAsk   = "Ask"
	ApprovalBlock = "Block"
)

// The presets a person picks from when they review a server's tools. Each
// expands, once, into explicit settings (ExpandApprovalPreset); none is
// stored or evaluated later.
const (
	// ApprovalPresetRecommended: rule Ask, each tool annotated readOnlyHint
	// true Allow, every other tool Ask.
	ApprovalPresetRecommended = "recommended"
	// ApprovalPresetAllowAll: rule Allow, every tool Allow.
	ApprovalPresetAllowAll = "allow-all"
	// ApprovalPresetAskAll: rule Ask, every tool Ask.
	ApprovalPresetAskAll = "ask-all"
)

// ApprovalPresets returns the preset names ExpandApprovalPreset accepts.
func ApprovalPresets() []string {
	return []string{ApprovalPresetRecommended, ApprovalPresetAllowAll, ApprovalPresetAskAll}
}

// ExpandApprovalPreset expands a preset into explicit settings for the given
// tools, the server's own tools as it lists them now (their own names). The
// result depends on the annotations only at this moment: it is stored as it
// is, and a tool the server adds later follows its rule.
func ExpandApprovalPreset(preset string, tools []mcp.Tool) (*musterv1alpha1.MCPServerApproval, error) {
	var rule string
	var settingFor func(mcp.Tool) string
	switch preset {
	case ApprovalPresetRecommended:
		rule = ApprovalAsk
		settingFor = func(t mcp.Tool) string {
			if t.Annotations.ReadOnlyHint != nil && *t.Annotations.ReadOnlyHint {
				return ApprovalAllow
			}
			return ApprovalAsk
		}
	case ApprovalPresetAllowAll:
		rule = ApprovalAllow
		settingFor = func(mcp.Tool) string { return ApprovalAllow }
	case ApprovalPresetAskAll:
		rule = ApprovalAsk
		settingFor = func(mcp.Tool) string { return ApprovalAsk }
	default:
		return nil, fmt.Errorf("unknown approval preset %q: use one of %s", preset, strings.Join(ApprovalPresets(), ", "))
	}
	approval := &musterv1alpha1.MCPServerApproval{Rule: rule}
	if len(tools) > 0 {
		approval.Tools = make(map[string]string, len(tools))
		for _, t := range tools {
			approval.Tools[t.Name] = settingFor(t)
		}
	}
	return approval, nil
}
