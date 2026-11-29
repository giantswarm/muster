package testing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kjson "k8s.io/apimachinery/pkg/util/json"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// scenarioFilesDir is the directory a test_apply file is relative to,
// inside the muster checkout.
var scenarioFilesDir = filepath.Join("internal", "testing")

// objectRef is a Kubernetes object a step names: its kind (any kind the
// control plane serves, matched without regard to case or as a resource
// name, optionally Kind.group), its name and namespace ("" for the
// instance's own).
type objectRef struct {
	kind      string
	name      string
	namespace string
}

// resolveKind accepts a kind, singular or plural resource name, optionally
// qualified by API group. Refresh on a miss to see CRDs added by earlier steps.
func (m *musterInstanceManager) resolveKind(kind string) (schema.GroupVersionKind, bool, error) {
	if kind == "" {
		kind = kindMCPServer
	}
	m.mu.RLock()
	gvk, found := m.objectKinds[strings.ToLower(kind)]
	m.mu.RUnlock()
	if !found {
		dc, err := discovery.NewDiscoveryClientForConfig(m.controlPlane.config)
		if err != nil {
			return gvk, false, fmt.Errorf("create Kubernetes discovery client: %w", err)
		}
		resources, err := dc.ServerPreferredResources()
		if err != nil {
			return gvk, false, fmt.Errorf("discover Kubernetes resources: %w", err)
		}
		kinds := indexObjectKinds(resources)
		m.mu.Lock()
		m.objectKinds = kinds
		m.mu.Unlock()
		gvk, found = kinds[strings.ToLower(kind)]
	}
	if !found {
		return gvk, false, fmt.Errorf("kind %q: the API server serves no such kind", kind)
	}
	if gvk.Empty() {
		return gvk, false, fmt.Errorf("kind %q occurs in multiple API groups: use Kind.group", kind)
	}
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	namespaced, err := m.controlPlane.client.IsObjectNamespaced(obj)
	return gvk, namespaced, err
}

// indexObjectKinds retains the preferred version and marks ambiguous bare names.
func indexObjectKinds(lists []*metav1.APIResourceList) map[string]schema.GroupVersionKind {
	kinds := make(map[string]schema.GroupVersionKind)
	for _, list := range lists {
		gv, err := schema.ParseGroupVersion(list.GroupVersion)
		if err != nil {
			continue
		}
		for _, resource := range list.APIResources {
			if strings.Contains(resource.Name, "/") {
				continue
			}
			gvk := gv.WithKind(resource.Kind)
			for _, alias := range []string{resource.Kind, resource.Name, resource.SingularName} {
				if alias == "" {
					continue
				}
				key := strings.ToLower(alias)
				kinds[key+"."+gv.Group] = gvk
				if other, exists := kinds[key]; exists && other != gvk {
					kinds[key] = schema.GroupVersionKind{}
				} else {
					kinds[key] = gvk
				}
			}
		}
	}
	return kinds
}

// objectNamespace is the namespace of a namespaced object: the one the step
// names, else the manifest's, else the instance's; "" for a cluster-scoped
// kind.
func objectNamespace(namespaced bool, step, manifest, instance string) string {
	switch {
	case !namespaced:
		return ""
	case step != "":
		return step
	case manifest != "":
		return manifest
	default:
		return instance
	}
}

// emptyObject returns an object of ref's kind, name and namespace.
func (m *musterInstanceManager) emptyObject(instanceID string, ref objectRef) (*unstructured.Unstructured, error) {
	ik, err := m.requireKubernetes(instanceID)
	if err != nil {
		return nil, err
	}
	gvk, namespaced, err := m.resolveKind(ref.kind)
	if err != nil {
		return nil, err
	}
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	obj.SetName(ref.name)
	obj.SetNamespace(objectNamespace(namespaced, ref.namespace, "", ik.namespace))
	return obj, nil
}

// GetObject reads an object of any kind as the API server stores it.
func (m *musterInstanceManager) GetObject(ctx context.Context, instanceID string, ref objectRef) (map[string]interface{}, error) {
	obj, err := m.emptyObject(instanceID, ref)
	if err != nil {
		return nil, err
	}
	if err := m.controlPlane.client.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
		return nil, fmt.Errorf("failed to get %s %s: %w", obj.GetKind(), ref.name, err)
	}
	return obj.Object, nil
}

// getObjectViaReplica reads through the selected replica's API server relay,
// so the result observes the same network partition as its muster process.
func (m *musterInstanceManager) getObjectViaReplica(ctx context.Context, instanceID string, ref objectRef, index int) (map[string]interface{}, error) {
	obj, err := m.emptyObject(instanceID, ref)
	if err != nil {
		return nil, err
	}
	proxy, err := m.replicaProxy(instanceID, index)
	if err != nil {
		return nil, err
	}
	config := rest.CopyConfig(m.controlPlane.config)
	config.Host = "https://" + proxy.addr()
	reader, err := client.New(config, client.Options{Mapper: m.controlPlane.client.RESTMapper()})
	if err != nil {
		return nil, fmt.Errorf("creating API client for replica %d: %w", index, err)
	}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
		return nil, fmt.Errorf("reading %s %s through replica %d: %w", obj.GetKind(), ref.name, index, err)
	}
	return obj.Object, nil
}

// PatchObject applies a JSON merge patch (RFC 7386: nested objects merge,
// null removes) to an object of any kind and returns it as stored.
func (m *musterInstanceManager) PatchObject(ctx context.Context, instanceID string, ref objectRef, patch map[string]interface{}) (map[string]interface{}, error) {
	obj, err := m.emptyObject(instanceID, ref)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(patch)
	if err != nil {
		return nil, fmt.Errorf("failed to render patch: %w", err)
	}
	if err := m.controlPlane.client.Patch(ctx, obj, client.RawPatch(types.MergePatchType, data)); err != nil {
		return nil, fmt.Errorf("failed to patch %s %s: %w", obj.GetKind(), ref.name, err)
	}
	return obj.Object, nil
}

// DeleteObject deletes an object of any kind.
func (m *musterInstanceManager) DeleteObject(ctx context.Context, instanceID string, ref objectRef) (*unstructured.Unstructured, error) {
	obj, err := m.emptyObject(instanceID, ref)
	if err != nil {
		return nil, err
	}
	if err := m.controlPlane.client.Delete(ctx, obj); err != nil {
		return nil, fmt.Errorf("failed to delete %s %s: %w", obj.GetKind(), ref.name, err)
	}
	return obj, nil
}

// ListObjects lists the objects of ref's kind in its namespace (every
// namespace's for a cluster-scoped kind) that carry every label of labels,
// oldest first.
func (m *musterInstanceManager) ListObjects(ctx context.Context, instanceID string, ref objectRef, labels map[string]string) ([]map[string]interface{}, error) {
	obj, err := m.emptyObject(instanceID, ref)
	if err != nil {
		return nil, err
	}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(obj.GroupVersionKind().GroupVersion().WithKind(obj.GetKind() + "List"))
	opts := []client.ListOption{client.MatchingLabels(labels)}
	if ns := obj.GetNamespace(); ns != "" {
		opts = append(opts, client.InNamespace(ns))
	}
	if err := m.controlPlane.client.List(ctx, list, opts...); err != nil {
		return nil, fmt.Errorf("failed to list %s: %w", obj.GetKind(), err)
	}
	sort.SliceStable(list.Items, func(i, j int) bool {
		ti, tj := list.Items[i].GetCreationTimestamp(), list.Items[j].GetCreationTimestamp()
		if !ti.Equal(&tj) {
			return ti.Before(&tj)
		}
		return list.Items[i].GetName() < list.Items[j].GetName()
	})
	items := make([]map[string]interface{}, len(list.Items))
	for i := range list.Items {
		items[i] = list.Items[i].Object
	}
	return items, nil
}

// ApplyObject creates manifest, or replaces the object of its kind and name
// when one exists, in namespace (the manifest's, else the instance's, for a
// namespaced kind), and returns it as stored. An object outside the
// instance's and its organizations' namespaces is deleted with the
// instance.
func (m *musterInstanceManager) ApplyObject(ctx context.Context, instanceID string, manifest map[string]interface{}, namespace string) (*unstructured.Unstructured, error) {
	ik, err := m.requireKubernetes(instanceID)
	if err != nil {
		return nil, err
	}
	// Convert YAML integers to the int64 values Kubernetes unstructured
	// objects accept, without rounding a large integer through float64.
	raw, err := json.Marshal(manifest)
	if err != nil {
		return nil, fmt.Errorf("encode manifest: %w", err)
	}
	obj := &unstructured.Unstructured{}
	if err := kjson.Unmarshal(raw, &obj.Object); err != nil {
		return nil, fmt.Errorf("decode manifest: %w", err)
	}
	if obj.GetKind() == "" || obj.GetAPIVersion() == "" {
		return nil, fmt.Errorf("a manifest needs apiVersion and kind")
	}
	if obj.GetName() == "" {
		return nil, fmt.Errorf("%s manifest needs metadata.name", obj.GetKind())
	}
	namespaced, err := m.controlPlane.client.IsObjectNamespaced(obj)
	if err != nil {
		return nil, err
	}
	obj.SetNamespace(objectNamespace(namespaced, namespace, obj.GetNamespace(), ik.namespace))
	obj.SetResourceVersion("")
	obj.SetManagedFields(nil)

	err = m.controlPlane.client.Create(ctx, obj)
	created := err == nil
	if apierrors.IsAlreadyExists(err) {
		existing := &unstructured.Unstructured{}
		existing.SetGroupVersionKind(obj.GroupVersionKind())
		if err := m.controlPlane.client.Get(ctx, client.ObjectKeyFromObject(obj), existing); err != nil {
			return nil, fmt.Errorf("failed to read %s %s to update it: %w", obj.GetKind(), obj.GetName(), err)
		}
		obj.SetResourceVersion(existing.GetResourceVersion())
		err = m.controlPlane.client.Update(ctx, obj)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to apply %s %s: %w", obj.GetKind(), obj.GetName(), err)
	}
	if ns := obj.GetNamespace(); created && ns != ik.namespace && !slices.Contains(ik.organizationNamespaces, ns) {
		m.mu.Lock()
		ik.appliedElsewhere = append(ik.appliedElsewhere, obj)
		m.mu.Unlock()
	}
	return obj, nil
}

// readManifests reads every document of a multi-document YAML file,
// skipping empty ones.
func readManifests(r io.Reader) ([]map[string]interface{}, error) {
	decoder := utilyaml.NewYAMLOrJSONDecoder(r, 4096)
	var docs []map[string]interface{}
	for {
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			if errors.Is(err, io.EOF) {
				return docs, nil
			}
			return nil, err
		}
		if len(raw) == 0 {
			continue
		}
		var doc map[string]interface{}
		if err := kjson.Unmarshal(raw, &doc); err != nil {
			return nil, fmt.Errorf("decode manifest: %w", err)
		}
		if len(doc) > 0 {
			docs = append(docs, doc)
		}
	}
}

// openScenarioFile opens fixtures beneath internal/testing, including when
// their path contains a symlink. The checkout supplies the fixture files.
func openScenarioFile(file string) (*os.File, error) {
	if !filepath.IsLocal(file) {
		return nil, fmt.Errorf("file %q must be relative to %s", file, scenarioFilesDir)
	}
	checkout, err := findMusterCheckout()
	if err != nil {
		return nil, err
	}
	return os.OpenInRoot(filepath.Join(checkout, scenarioFilesDir), file)
}

// ApplyFile applies every document of file, in order.
func (m *musterInstanceManager) ApplyFile(ctx context.Context, instanceID, file, namespace string) ([]*unstructured.Unstructured, error) {
	f, err := openScenarioFile(file)
	if err != nil {
		return nil, fmt.Errorf("file %s: %w", file, err)
	}
	defer func() { _ = f.Close() }()
	docs, err := readManifests(f)
	if err != nil {
		return nil, fmt.Errorf("file %s: %w", file, err)
	}
	if len(docs) == 0 {
		return nil, fmt.Errorf("file %s holds no object", file)
	}
	applied := make([]*unstructured.Unstructured, 0, len(docs))
	for i, doc := range docs {
		obj, err := m.ApplyObject(ctx, instanceID, doc, namespace)
		if err != nil {
			return applied, fmt.Errorf("file %s, document %d: %w", file, i+1, err)
		}
		applied = append(applied, obj)
	}
	return applied, nil
}

// applyResources applies pre_configuration.resources, in order, before
// muster serve starts.
func (m *musterInstanceManager) applyResources(ctx context.Context, instanceID string, config *MusterPreConfiguration, logger TestLogger) error {
	if config == nil || len(config.Resources) == 0 {
		return nil
	}
	for i, res := range config.Resources {
		obj, err := m.ApplyObject(ctx, instanceID, res.Manifest, res.Namespace)
		if err != nil {
			return fmt.Errorf("pre_configuration.resources[%d]: %w", i, err)
		}
		if m.debug {
			logger.Debug("☸️  Applied %s %s/%s before the start\n", obj.GetKind(), obj.GetNamespace(), obj.GetName())
		}
	}
	return nil
}

// deleteAppliedElsewhere deletes what the instance applied outside its own
// and its organizations' namespaces, which outlive it otherwise.
func (m *musterInstanceManager) deleteAppliedElsewhere(ctx context.Context, instanceID string, ik *instanceKubernetes, logger TestLogger) {
	// Delete dependants before the CRDs or namespaces earlier manifests created.
	for _, obj := range slices.Backward(ik.appliedElsewhere) {
		uid := obj.GetUID()
		if err := m.controlPlane.client.Delete(ctx, obj, client.Preconditions{UID: &uid}); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			logger.Debug("Failed to delete %s %s/%s created by %s: %v\n", obj.GetKind(), obj.GetNamespace(), obj.GetName(), instanceID, err)
		}
	}
}
