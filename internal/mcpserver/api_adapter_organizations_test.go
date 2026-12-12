package mcpserver

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/config"
)

// noNamespaceReads refuses every Namespace read, as the API server does for
// a ServiceAccount that may not read namespaces.
type noNamespaceReads struct{ *namespacedClient }

func (noNamespaceReads) Get(_ context.Context, key ctrlclient.ObjectKey, _ ctrlclient.Object, _ ...ctrlclient.GetOption) error {
	return fmt.Errorf("namespaces %q is forbidden", key.Name)
}

func (noNamespaceReads) List(context.Context, ctrlclient.ObjectList, ...ctrlclient.ListOption) error {
	return fmt.Errorf("namespaces is forbidden")
}

// TestAdapterServesTheOrganizationsNamespaces: without a namespace selector,
// the servers of muster's namespace and of every organization principal's
// namespace are listed and got by their key, without a Namespace read; those
// of other namespaces stay unknown.
func TestAdapterServesTheOrganizationsNamespaces(t *testing.T) {
	adapter := NewAdapterWithClient(noNamespaceReads{threeGitHubs()}, "agent-platform")
	adapter.SetScope(Scope{Organizations: []string{"org-a"}})

	assert.ElementsMatch(t, []string{"github", "org-a/github"}, listedKeys(t, adapter))
	namespaces, err := adapter.ServedNamespaces(t.Context())
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"agent-platform", "org-a"}, namespaces)

	served, err := adapter.GetMCPServer(t.Context(), "org-a/github")
	require.NoError(t, err)
	assert.Equal(t, "org-a", served.Namespace)

	_, err = adapter.GetMCPServer(t.Context(), "agents-a-x7k2p/github")
	assert.True(t, api.IsNotFound(err), "a namespace no organization principal names is not served: %v", err)
}

// TestAdapterServesTheOrganizationsBesidesTheSelected: an organization
// principal's namespace is served whatever the namespace selectors say, and
// the namespaces they select stay served.
func TestAdapterServesTheOrganizationsBesidesTheSelected(t *testing.T) {
	c := threeGitHubs()
	c.namespaces = []corev1.Namespace{
		namespace("agent-platform", nil),
		namespace("agents-a-x7k2p", map[string]string{"agent-platform.giantswarm.io/organization": "a"}),
		namespace("org-a", nil),
	}
	selector, err := labels.Parse("agent-platform.giantswarm.io/organization")
	require.NoError(t, err)

	for name, namespaces := range map[string]config.NamespaceSelectors{
		"one selector":  {selector},
		"two selectors": {selector, labels.SelectorFromSet(labels.Set{"kubernetes.io/metadata.name": "public-agents"})},
	} {
		t.Run(name, func(t *testing.T) {
			adapter := NewAdapterWithClient(c, "agent-platform")
			adapter.SetScope(Scope{Namespaces: namespaces, Organizations: []string{"org-a"}})

			assert.ElementsMatch(t, []string{"github", "agents-a-x7k2p/github", "org-a/github"}, listedKeys(t, adapter))
			for _, key := range []string{"agents-a-x7k2p/github", "org-a/github"} {
				_, err := adapter.GetMCPServer(t.Context(), key)
				assert.NoError(t, err, key)
			}
		})
	}
}

// TestScopeServesOtherNamespaces: servers outside muster's namespace are
// served with a namespace selector or an organization principal, and only
// then.
func TestScopeServesOtherNamespaces(t *testing.T) {
	assert.False(t, Scope{}.ServesOtherNamespaces())
	assert.False(t, Scope{Servers: labels.Everything()}.ServesOtherNamespaces(), "a server selector names no namespace")
	assert.True(t, Scope{Organizations: []string{"org-a"}}.ServesOtherNamespaces())
	assert.True(t, Scope{Namespaces: config.NamespaceSelectors{labels.Everything()}}.ServesOtherNamespaces())
}
