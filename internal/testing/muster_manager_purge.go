package testing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// namespacedResources returns every namespaced resource the control plane
// serves that can be listed and deleted by collection, at its preferred
// version: what a namespace can hold.
func (m *musterInstanceManager) namespacedResources() ([]schema.GroupVersionKind, error) {
	dc, err := discovery.NewDiscoveryClientForConfig(m.controlPlane.config)
	if err != nil {
		return nil, fmt.Errorf("failed to create a discovery client: %w", err)
	}
	lists, err := discovery.ServerPreferredNamespacedResources(dc)
	if err != nil && len(lists) == 0 {
		return nil, fmt.Errorf("failed to discover the namespaced resources: %w", err)
	}
	var kinds []schema.GroupVersionKind
	for _, list := range lists {
		gv, err := schema.ParseGroupVersion(list.GroupVersion)
		if err != nil {
			continue
		}
		for _, r := range list.APIResources {
			if !slices.Contains(r.Verbs, "list") || !slices.Contains(r.Verbs, "deletecollection") || r.Kind == "Event" {
				continue
			}
			kinds = append(kinds, gv.WithKind(r.Kind))
		}
	}
	return kinds, nil
}

// purgeNamespace deletes every object of namespace, finalizers removed from
// those that would stay terminating: the muster that set them is gone, and
// the next scenario of the same organization must find the namespace as
// empty as the first did.
func (m *musterInstanceManager) purgeNamespace(ctx context.Context, namespace string) error {
	kinds, err := m.namespacedResources()
	if err != nil {
		return err
	}
	var errs []error
	for _, gvk := range kinds {
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(gvk)
		if err := m.controlPlane.client.DeleteAllOf(ctx, obj, client.InNamespace(namespace)); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsMethodNotSupported(err) {
			errs = append(errs, fmt.Errorf("%s: %w", gvk.Kind, err))
			continue
		}
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		if err := m.controlPlane.client.List(ctx, list, client.InNamespace(namespace)); err != nil {
			continue
		}
		for i := range list.Items {
			item := &list.Items[i]
			if len(item.GetFinalizers()) == 0 {
				continue
			}
			patch, _ := json.Marshal(map[string]interface{}{"metadata": map[string]interface{}{"finalizers": nil}})
			if err := m.controlPlane.client.Patch(ctx, item, client.RawPatch(types.MergePatchType, patch)); err != nil && !apierrors.IsNotFound(err) {
				errs = append(errs, fmt.Errorf("%s %s: %w", gvk.Kind, item.GetName(), err))
			}
		}
	}
	return errors.Join(errs...)
}
