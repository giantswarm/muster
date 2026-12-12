package mcpserver

import (
	"context"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/giantswarm/muster/v5/internal/config"
	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// Scope selects the MCPServer objects muster serves in Kubernetes mode, as
// prometheus-operator's serviceMonitorNamespaceSelector and
// serviceMonitorSelector do for ServiceMonitors.
type Scope struct {
	// Namespaces selects the namespaces besides muster's whose servers are
	// served: empty, none; an entry that is labels.Everything(), every one;
	// otherwise the namespaces whose labels at least one entry matches.
	Namespaces config.NamespaceSelectors

	// Organizations are the namespaces of the organization principals
	// (config.OrganizationNamespaces), served whatever Namespaces says: an
	// organization's principal calls the servers of its namespace. They are
	// named, so muster reads no Namespace object for them.
	Organizations []string

	// Servers selects the served objects by their labels, in muster's
	// namespace too: nil, every one.
	Servers labels.Selector
}

// ServesOtherNamespaces reports whether servers outside muster's namespace
// are served: a namespace selector or an organization principal names some.
func (s Scope) ServesOtherNamespaces() bool {
	return s.Namespaces.Any() || len(s.Organizations) > 0
}

// servesByName reports whether the servers of namespace are served without
// reading its labels: muster's namespace and the organizations'.
func (s Scope) servesByName(namespace, musterNamespace string) bool {
	return namespace == musterNamespace || slices.Contains(s.Organizations, namespace)
}

// servesObject reports whether the object's labels match Servers.
func (s Scope) servesObject(server *musterv1alpha1.MCPServer) bool {
	return s.Servers == nil || s.Servers.Matches(labels.Set(server.Labels))
}

// servedNamespace reports whether the servers of namespace are served: those
// of musterNamespace and of the organizations always, those of another
// namespace when an entry of Namespaces selects it. A namespace that does not
// exist is not served, unless it is named.
func (s Scope) servedNamespace(ctx context.Context, c ctrlclient.Reader, namespace, musterNamespace string) (bool, error) {
	if s.servesByName(namespace, musterNamespace) {
		return true, nil
	}
	if !s.Namespaces.Any() {
		return false, nil
	}
	if s.Namespaces.Everything() {
		return true, nil
	}
	var ns corev1.Namespace
	if err := c.Get(ctx, ctrlclient.ObjectKey{Name: namespace}, &ns); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("read namespace %s: %w", namespace, err)
	}
	return s.Namespaces.Matches(labels.Set(ns.Labels)), nil
}

// servedNamespaces returns the test servedNamespace answers, with one list of
// the namespaces. With one entry the API server filters the list by it; with
// more, every namespace is listed and matched here: lists taken one per entry
// could each miss a namespace whose labels move it from one entry to another
// between them, and its servers would stop and their sign-ins be swept.
func (s Scope) servedNamespaces(ctx context.Context, c ctrlclient.Reader, musterNamespace string) (func(string) bool, error) {
	if !s.Namespaces.Any() {
		return func(namespace string) bool { return s.servesByName(namespace, musterNamespace) }, nil
	}
	if s.Namespaces.Everything() {
		return func(string) bool { return true }, nil
	}
	var opts []ctrlclient.ListOption
	if len(s.Namespaces) == 1 {
		opts = append(opts, ctrlclient.MatchingLabelsSelector{Selector: s.Namespaces[0]})
	}
	var list corev1.NamespaceList
	if err := c.List(ctx, &list, opts...); err != nil {
		return nil, fmt.Errorf("list the namespaces of the namespace selectors: %w", err)
	}
	selected := make(map[string]bool, len(list.Items))
	for i := range list.Items {
		if s.Namespaces.Matches(labels.Set(list.Items[i].Labels)) {
			selected[list.Items[i].Name] = true
		}
	}
	return func(namespace string) bool { return selected[namespace] || s.servesByName(namespace, musterNamespace) }, nil
}
