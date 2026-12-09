package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/labels"
)

func TestLabelSelectorFromYAML(t *testing.T) {
	var cfg MusterConfig
	require.NoError(t, yaml.Unmarshal([]byte(`
mcpServerNamespaceSelector:
  matchLabels:
    agent-platform.giantswarm.io/organization: acme
mcpServerSelector:
  matchExpressions:
    - key: tier
      operator: In
      values: [gold, silver]
`), &cfg))

	ns, err := cfg.MCPServerNamespaceSelector.Selector()
	require.NoError(t, err)
	assert.True(t, ns.Matches(labels.Set{"agent-platform.giantswarm.io/organization": "acme"}))
	assert.False(t, ns.Matches(labels.Set{"agent-platform.giantswarm.io/organization": "other"}))

	servers, err := cfg.MCPServerSelector.Selector()
	require.NoError(t, err)
	assert.True(t, servers.Matches(labels.Set{"tier": "gold"}))
	assert.False(t, servers.Matches(labels.Set{}))
}

// TestLabelSelectorUnsetAndEmpty: an unset selector is nil, `{}` matches
// every label set.
func TestLabelSelectorUnsetAndEmpty(t *testing.T) {
	var unset MusterConfig
	require.NoError(t, yaml.Unmarshal([]byte(`namespace: muster`), &unset))
	selector, err := unset.MCPServerNamespaceSelector.Selector()
	require.NoError(t, err)
	assert.Nil(t, selector)

	var empty MusterConfig
	require.NoError(t, yaml.Unmarshal([]byte(`mcpServerNamespaceSelector: {}`), &empty))
	selector, err = empty.MCPServerNamespaceSelector.Selector()
	require.NoError(t, err)
	require.NotNil(t, selector)
	assert.True(t, selector.Matches(labels.Set{"anything": "x"}))
	assert.True(t, selector.Matches(labels.Set{}))
}

func TestLabelSelectorRefusesABadOperator(t *testing.T) {
	_, err := (&LabelSelector{MatchExpressions: []LabelSelectorRequirement{{Key: "tier", Operator: "Near"}}}).Selector()
	require.ErrorContains(t, err, "invalid label selector")
}

// TestMCPServerNamespaces: muster reads mcpServerNamespaceSelector as a list
// of one entry, unchanged, and mcpServerNamespaceSelectors as entries ORed.
// It refuses an entry of the list that would select every namespace, both
// keys set, and an invalid entry.
func TestMCPServerNamespaces(t *testing.T) {
	organization := labels.Set{"kubernetes.io/metadata.name": "agents-a", "agent-platform.giantswarm.io/organization": "a"}
	public := labels.Set{"kubernetes.io/metadata.name": "public-agents"}
	other := labels.Set{"kubernetes.io/metadata.name": "kagent"}

	tests := []struct {
		name       string
		yaml       string
		wantErr    string
		any        bool
		everything bool
		selects    []labels.Set
		skips      []labels.Set
	}{
		{name: "neither set: none", yaml: `namespace: muster`},
		{name: "an empty list: none", yaml: `mcpServerNamespaceSelectors: []`},
		{name: "the single selector {}: every namespace", yaml: `mcpServerNamespaceSelector: {}`, any: true, everything: true, selects: []labels.Set{other}},
		{
			name: "the single selector: the namespaces it matches",
			yaml: `
mcpServerNamespaceSelector:
  matchExpressions:
    - {key: agent-platform.giantswarm.io/organization, operator: Exists}
`,
			any: true, selects: []labels.Set{organization}, skips: []labels.Set{public, other},
		},
		{
			name: "the list: the namespaces any entry matches",
			yaml: `
mcpServerNamespaceSelectors:
  - matchExpressions:
      - {key: agent-platform.giantswarm.io/organization, operator: Exists}
  - matchLabels:
      kubernetes.io/metadata.name: public-agents
`,
			any: true, selects: []labels.Set{organization, public}, skips: []labels.Set{other},
		},
		{
			name: "an empty entry",
			yaml: `
mcpServerNamespaceSelectors:
  - matchLabels:
      kubernetes.io/metadata.name: public-agents
  - {}
`,
			wantErr: "mcpServerNamespaceSelectors[1] selects every namespace",
		},
		{
			name:    "a null entry",
			yaml:    `mcpServerNamespaceSelectors: [null]`,
			wantErr: "mcpServerNamespaceSelectors[0] selects every namespace",
		},
		{
			name: "a bare entry beside a valid one",
			yaml: `
mcpServerNamespaceSelectors:
  - matchLabels:
      kubernetes.io/metadata.name: public-agents
  -
`,
			wantErr: "mcpServerNamespaceSelectors[1] selects every namespace",
		},
		{
			name: "an entry with empty matchLabels and matchExpressions",
			yaml: `
mcpServerNamespaceSelectors:
  - matchLabels: {}
    matchExpressions: []
`,
			wantErr: "mcpServerNamespaceSelectors[0] selects every namespace",
		},
		{
			name: "both set",
			yaml: `
mcpServerNamespaceSelector: {}
mcpServerNamespaceSelectors:
  - matchLabels:
      kubernetes.io/metadata.name: public-agents
`,
			wantErr: "not both",
		},
		{
			name: "an invalid entry",
			yaml: `
mcpServerNamespaceSelectors:
  - matchExpressions:
      - {key: tier, operator: Near}
`,
			wantErr: "mcpServerNamespaceSelectors[0]: invalid label selector",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var cfg MusterConfig
			require.NoError(t, yaml.Unmarshal([]byte(tt.yaml), &cfg))
			selectors, err := cfg.MCPServerNamespaces()
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.any, selectors.Any())
			assert.Equal(t, tt.everything, selectors.Everything())
			for _, set := range tt.selects {
				assert.True(t, selectors.Matches(set), "selects %v", set)
			}
			for _, set := range tt.skips {
				assert.False(t, selectors.Matches(set), "does not select %v", set)
			}
		})
	}
}
