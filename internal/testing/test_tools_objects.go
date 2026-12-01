package testing

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/muster/v5/internal/api"
)

// objectRefArgs reads kind, name and namespace from a step's arguments;
// name is required when needName.
func objectRefArgs(args map[string]interface{}, needName bool) (objectRef, error) {
	var ref objectRef
	var err error
	if ref.kind, _, err = stringArg(args, "kind"); err != nil {
		return ref, err
	}
	if ref.name, _, err = stringArg(args, "name"); err != nil {
		return ref, err
	}
	if ref.namespace, _, err = stringArg(args, keyNamespace); err != nil {
		return ref, err
	}
	if needName && ref.name == "" {
		return ref, fmt.Errorf("name argument is required")
	}
	return ref, nil
}

// handleApply applies Kubernetes objects the way kubectl apply does for a
// new object, and replaces an existing one of the same kind and name: one
// manifest, or every document of a multi-document YAML file relative to
// internal/testing/. Definitions are applied in steps because muster's
// controllers are level-triggered: an object applied after the start is the
// case that matters.
//
// Args:
//   - manifest: an object as it would be written to a file; or
//   - file: a path relative to internal/testing/ (e.g.
//     "fixtures/harness/configmaps.yaml");
//   - namespace: Optional. The namespace of namespaced objects; the
//     manifest's, else the instance's, when omitted.
//
// Answers {applied: [{kind, name, namespace}]}; for a manifest also the
// object as stored, flattened as test_get_cr answers it.
func (h *TestToolsHandler) handleApply(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	if h.instanceManager == nil || h.currentInstance == nil {
		return nil, fmt.Errorf("instance manager or current instance not available")
	}
	namespace, _, err := stringArg(args, keyNamespace)
	if err != nil {
		return nil, err
	}
	file, hasFile, err := stringArg(args, "file")
	if err != nil {
		return nil, err
	}
	manifest, hasManifest := args["manifest"].(map[string]interface{})
	if hasFile == hasManifest {
		return nil, fmt.Errorf("give test_apply exactly one of manifest (an object) and file (a path relative to %s)", scenarioFilesDir)
	}
	if hasFile {
		objs, err := h.instanceManager.ApplyFile(ctx, h.currentInstance.ID, file, namespace)
		if err != nil {
			return nil, err
		}
		return map[string]interface{}{
			api.FieldSuccess: true,
			api.FieldMessage: fmt.Sprintf("Applied %d object(s) from %s", len(objs), file),
			"applied":        appliedList(objs),
			"count":          len(objs),
		}, nil
	}
	obj, err := h.instanceManager.ApplyObject(ctx, h.currentInstance.ID, manifest, namespace)
	if err != nil {
		return nil, err
	}
	result := crResult(obj.Object, fmt.Sprintf("Applied %s '%s'", obj.GetKind(), obj.GetName()))
	result["applied"] = appliedList([]*unstructured.Unstructured{obj})
	result["count"] = 1
	return result, nil
}

// appliedList is what test_apply answers about the objects it applied.
func appliedList(objs []*unstructured.Unstructured) []interface{} {
	applied := make([]interface{}, len(objs))
	for i, obj := range objs {
		applied[i] = map[string]interface{}{"kind": obj.GetKind(), "name": obj.GetName(), keyNamespace: obj.GetNamespace()}
	}
	return applied
}

// handleListCRs lists the objects of a kind, any kind the API server serves.
//
// Args:
//   - kind: Required.
//   - namespace: Optional; the instance's when omitted (ignored for a
//     cluster-scoped kind).
//   - labels: Optional. An object of labels every item must carry.
//
// Answers {count, items}, the items as stored (metadata, spec, status),
// oldest first.
func (h *TestToolsHandler) handleListCRs(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	if h.instanceManager == nil || h.currentInstance == nil {
		return nil, fmt.Errorf("instance manager or current instance not available")
	}
	ref, err := objectRefArgs(args, false)
	if err != nil {
		return nil, err
	}
	if ref.kind == "" {
		return nil, fmt.Errorf("kind argument is required")
	}
	labels := map[string]string{}
	if raw, ok := args["labels"]; ok && raw != nil {
		m, ok := raw.(map[string]interface{})
		if !ok {
			return nil, fmt.Errorf("labels must be an object of label values, got %T", raw)
		}
		for k, v := range m {
			labels[k] = fmt.Sprintf("%v", v)
		}
	}
	items, err := h.instanceManager.ListObjects(ctx, h.currentInstance.ID, ref, labels)
	if err != nil {
		return nil, err
	}
	list := make([]interface{}, len(items))
	for i, item := range items {
		list[i] = item
	}
	return map[string]interface{}{
		api.FieldSuccess: true,
		api.FieldMessage: fmt.Sprintf("Listed %d %s", len(items), ref.kind),
		"count":          len(items),
		"items":          list,
	}, nil
}

// handleDeleteCR deletes an object of any kind.
//
// Args: kind (required), name (required), namespace (optional; the
// instance's when omitted).
func (h *TestToolsHandler) handleDeleteCR(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	if h.instanceManager == nil || h.currentInstance == nil {
		return nil, fmt.Errorf("instance manager or current instance not available")
	}
	ref, err := objectRefArgs(args, true)
	if err != nil {
		return nil, err
	}
	if ref.kind == "" {
		return nil, fmt.Errorf("kind argument is required")
	}
	obj, err := h.instanceManager.DeleteObject(ctx, h.currentInstance.ID, ref)
	if err != nil {
		return nil, err
	}
	return map[string]interface{}{
		api.FieldSuccess: true,
		api.FieldMessage: fmt.Sprintf("Deleted %s '%s'", obj.GetKind(), obj.GetName()),
		"deleted":        true,
		"kind":           obj.GetKind(),
		"name":           obj.GetName(),
		keyNamespace:     obj.GetNamespace(),
	}, nil
}
