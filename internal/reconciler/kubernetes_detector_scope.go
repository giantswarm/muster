package reconciler

import (
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/config"
	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// WatchMCPServerScope sets the MCPServer objects muster serves (the
// configuration's mcpServerNamespaceSelector or mcpServerNamespaceSelectors,
// and mcpServerSelector). With a namespace selector the detector watches
// MCPServer objects of every namespace, and, when the selectors read labels,
// Namespace objects too: a namespace whose labels change whether any selector
// selects it has each of its servers reconciled, so they start or go as the
// selectors now say. With a server selector, a change of an object's labels
// that changes whether it is selected is reconciled. Call it before Start.
func (d *KubernetesDetector) WatchMCPServerScope(namespaces config.NamespaceSelectors, servers labels.Selector) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.mcpServerNamespaces = namespaces
	d.mcpServerSelector = servers
	d.mcpServersInAllNamespaces = namespaces.Any()
}

// WatchOrganizationNamespaces widens the watch of Workflow and MCPServer
// objects to the namespaces with an organization principal, besides
// muster's: muster serves an organization's servers whatever the namespace
// selectors say. Call it before Start.
func (d *KubernetesDetector) WatchOrganizationNamespaces(namespaces []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.organizationNamespaces = namespaces
}

// watchesMCPServersOf reports whether the detector watches the MCPServer
// objects of namespace, besides muster's.
func (d *KubernetesDetector) watchesMCPServersOf(namespace string) bool {
	return d.mcpServersInAllNamespaces || slices.Contains(d.organizationNamespaces, namespace)
}

// watchesNamespaces reports whether the detector watches Namespace objects.
func (d *KubernetesDetector) watchesNamespaces() bool {
	return d.mcpServerNamespaces.Any() && !d.mcpServerNamespaces.Everything()
}

// setupNamespaceInformer watches Namespace objects whose labels decide
// whether their servers are served.
func (d *KubernetesDetector) setupNamespaceInformer() error {
	informer, err := d.cache.GetInformer(d.ctx, &corev1.Namespace{})
	if err != nil {
		return err
	}
	registration, err := informer.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		UpdateFunc: func(oldObj, newObj interface{}) {
			oldNS, oldOK := oldObj.(*corev1.Namespace)
			newNS, newOK := newObj.(*corev1.Namespace)
			if !oldOK || !newOK {
				return
			}
			if d.mcpServerNamespaces.Matches(labels.Set(oldNS.Labels)) != d.mcpServerNamespaces.Matches(labels.Set(newNS.Labels)) {
				// Its servers start or go, and with them the names they
				// keep against the servers of other namespaces.
				d.reconcileShadowedNamespaces(d.reconcileNamespace(newNS.Name)...)
			}
		},
	})
	if err != nil {
		return err
	}
	d.mu.Lock()
	d.informerRegistrations = append(d.informerRegistrations, registration)
	d.mu.Unlock()
	return nil
}

// selectionChanged reports whether an update moved an object in or out of
// mcpServerSelector.
func (d *KubernetesDetector) selectionChanged(oldObj, newObj client.Object) bool {
	if d.mcpServerSelector == nil {
		return false
	}
	return d.mcpServerSelector.Matches(labels.Set(oldObj.GetLabels())) != d.mcpServerSelector.Matches(labels.Set(newObj.GetLabels()))
}

// reconcileShadowedNamespaces reconciles the servers of the watched
// namespaces whose exposed names one of objects can take
// (api.ShadowingServer). A server of muster's namespace or of a platform
// namespace can take those of the namespace named by the part of its
// toolPrefix (else its name), or of its family name, before the first '_';
// a server of any namespace can take those of a platform namespace, whose
// servers' names carry no namespace. A server gives way to the other, whatever
// the order in which the two appear, and comes back once it goes.
func (d *KubernetesDetector) reconcileShadowedNamespaces(objects ...client.Object) {
	if !d.mcpServersInAllNamespaces && len(d.organizationNamespaces) == 0 {
		return
	}
	seen := make(map[string]bool)
	reconcile := func(namespace, own string) {
		if namespace == "" || namespace == d.namespace || namespace == own || seen[namespace] || !d.watchesMCPServersOf(namespace) {
			return
		}
		seen[namespace] = true
		d.reconcileNamespace(namespace)
	}
	for _, obj := range objects {
		server, ok := obj.(*musterv1alpha1.MCPServer)
		if !ok {
			continue
		}
		for _, namespace := range api.PlatformNamespaces() {
			reconcile(namespace, server.Namespace)
		}
		if server.Namespace != d.namespace && !api.IsPlatformNamespace(server.Namespace) {
			continue
		}
		prefix := server.Spec.ToolPrefix
		if prefix == "" {
			prefix = server.Name
		}
		heads := []string{prefix}
		if server.Spec.Family != nil {
			heads = append(heads, server.Spec.Family.Name)
		}
		for _, head := range heads {
			namespace, _, _ := strings.Cut(head, "_")
			reconcile(namespace, server.Namespace)
		}
	}
}

// reconcileNamespace emits an update for every MCPServer object of
// namespace in the cache, and returns those objects.
func (d *KubernetesDetector) reconcileNamespace(namespace string) []client.Object {
	if !d.synced.Load() {
		return nil
	}
	var list musterv1alpha1.MCPServerList
	if err := d.cache.List(d.ctx, &list, client.InNamespace(namespace)); err != nil {
		logging.Warn("KubernetesDetector", "Cannot list the MCPServers of namespace %s to reconcile them: %v", namespace, err)
		return nil
	}
	objects := make([]client.Object, 0, len(list.Items))
	for i := range list.Items {
		objects = append(objects, &list.Items[i])
		d.sendChangeEvent(ChangeEvent{
			Type:      ResourceTypeMCPServer,
			Name:      list.Items[i].Name,
			Namespace: namespace,
			Operation: OperationUpdate,
			Timestamp: time.Now(),
			Source:    SourceKubernetes,
		})
	}
	return objects
}

// setupScopeInformers sets up the Namespace informer when the namespace
// selectors read labels.
func (d *KubernetesDetector) setupScopeInformers() error {
	d.mu.RLock()
	watch := d.watchesNamespaces()
	d.mu.RUnlock()
	if !watch {
		return nil
	}
	return d.setupNamespaceInformer()
}
