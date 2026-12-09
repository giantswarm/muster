package config

import (
	"errors"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

// LabelSelector is a Kubernetes label selector (metav1.LabelSelector) in
// muster's YAML configuration, which yaml.v3 reads by these tags rather than
// by the json tags of the Kubernetes type.
type LabelSelector struct {
	MatchLabels      map[string]string          `yaml:"matchLabels,omitempty"`
	MatchExpressions []LabelSelectorRequirement `yaml:"matchExpressions,omitempty"`
}

// LabelSelectorRequirement is one entry of LabelSelector.MatchExpressions.
type LabelSelectorRequirement struct {
	Key      string   `yaml:"key"`
	Operator string   `yaml:"operator"`
	Values   []string `yaml:"values,omitempty"`
}

// Selector converts s with metav1.LabelSelectorAsSelector. A nil s gives a
// nil selector; an empty one matches everything.
func (s *LabelSelector) Selector() (labels.Selector, error) {
	if s == nil {
		return nil, nil
	}
	selector := &metav1.LabelSelector{MatchLabels: s.MatchLabels}
	for _, r := range s.MatchExpressions {
		selector.MatchExpressions = append(selector.MatchExpressions, metav1.LabelSelectorRequirement{
			Key:      r.Key,
			Operator: metav1.LabelSelectorOperator(r.Operator),
			Values:   r.Values,
		})
	}
	converted, err := metav1.LabelSelectorAsSelector(selector)
	if err != nil {
		return nil, fmt.Errorf("invalid label selector: %w", err)
	}
	return converted, nil
}

// NamespaceSelectors selects namespaces with label selectors, ORed as the
// peers of a NetworkPolicy rule: a namespace is selected when at least one
// entry matches its labels. Empty, it selects none.
type NamespaceSelectors []labels.Selector

// Any reports whether the selectors can select a namespace at all.
func (s NamespaceSelectors) Any() bool {
	return len(s) > 0
}

// Everything reports whether an entry selects every namespace without
// reading its labels: the single selector `{}`.
func (s NamespaceSelectors) Everything() bool {
	for _, selector := range s {
		if selector.Empty() {
			return true
		}
	}
	return false
}

// Matches reports whether at least one entry matches the labels of a
// namespace.
func (s NamespaceSelectors) Matches(namespaceLabels labels.Labels) bool {
	for _, selector := range s {
		if selector.Matches(namespaceLabels) {
			return true
		}
	}
	return false
}

// errBothNamespaceSelectors refuses a configuration that sets the single
// selector and the list.
var errBothNamespaceSelectors = errors.New("set mcpServerNamespaceSelector or mcpServerNamespaceSelectors, not both")

// MCPServerNamespaces returns the namespaces besides Namespace whose
// MCPServer objects muster serves: mcpServerNamespaceSelector as a list of
// one entry, or the entries of mcpServerNamespaceSelectors. It refuses both
// set, and an entry of the list that selects every namespace (no matchLabels
// and no matchExpressions): only the single selector `{}` may do that.
func (c *MusterConfig) MCPServerNamespaces() (NamespaceSelectors, error) {
	if c.MCPServerNamespaceSelector != nil && len(c.MCPServerNamespaceSelectors) > 0 {
		return nil, errBothNamespaceSelectors
	}
	if c.MCPServerNamespaceSelector != nil {
		selector, err := c.MCPServerNamespaceSelector.Selector()
		if err != nil {
			return nil, fmt.Errorf("mcpServerNamespaceSelector: %w", err)
		}
		return NamespaceSelectors{selector}, nil
	}
	var selectors NamespaceSelectors
	for i, entry := range c.MCPServerNamespaceSelectors {
		selector, err := entry.Selector()
		if err != nil {
			return nil, fmt.Errorf("mcpServerNamespaceSelectors[%d]: %w", i, err)
		}
		// A null entry gives a nil selector, an empty one labels.Everything().
		if selector == nil || selector.Empty() {
			return nil, fmt.Errorf("mcpServerNamespaceSelectors[%d] selects every namespace: give it matchLabels or matchExpressions", i)
		}
		selectors = append(selectors, selector)
	}
	return selectors, nil
}
