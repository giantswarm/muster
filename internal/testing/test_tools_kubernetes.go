package testing

import (
	"context"
	"fmt"

	"github.com/giantswarm/muster/v5/internal/api"
)

// handleSetAPIServerReachable takes the API server away from the scenario's
// Kubernetes-mode instance (reachable: false -- the proxy closes, muster's
// watches end, its next request is refused) or gives it back (reachable:
// true). Neither touches the control plane itself, nor the other instances
// sharing it. With replica, only that replica's relay: its process keeps
// running cut off (a partitioned leader) while the others keep theirs.
// args: reachable (bool, required), replica (optional; every replica when
// omitted).
func (h *TestToolsHandler) handleSetAPIServerReachable(_ context.Context, args map[string]interface{}) (interface{}, error) {
	if h.instanceManager == nil || h.currentInstance == nil {
		return nil, fmt.Errorf("instance manager or current instance not available")
	}
	reachable, ok := args["reachable"].(bool)
	if !ok {
		return nil, fmt.Errorf("reachable argument (true or false) is required")
	}
	index, onlyOne, err := h.replicaArg(args)
	if err != nil {
		return nil, err
	}
	views := replicaViews(h.currentInstance)
	names := replicaNames(views)
	var affected []string
	addresses := []string{}
	for i, view := range views {
		if onlyOne && i != index {
			continue
		}
		if err := h.instanceManager.SetReplicaAPIServerReachable(h.currentInstance.ID, i, reachable); err != nil {
			return nil, err
		}
		affected = append(affected, names[i])
		addresses = append(addresses, view.APIServerAddr)
	}
	message := "API server unreachable for this instance: its proxy is closed"
	if reachable {
		message = "API server reachable again for this instance"
	}
	if onlyOne {
		message = fmt.Sprintf("API server unreachable for %s: its proxy is closed", names[index])
		if reachable {
			message = fmt.Sprintf("API server reachable again for %s", names[index])
		}
	}
	return map[string]interface{}{
		api.FieldSuccess: true,
		api.FieldMessage: message,
		"reachable":      reachable,
		"address":        addresses[0],
		"replicas":       affected,
	}, nil
}

// handlePatchCR applies a JSON merge patch to an object -- the way kubectl
// patch --type merge does -- so the reconciler is driven by a real update.
// Nested objects merge, null removes a field. args: name (required), patch
// (object, required), kind (any kind the API server serves; MCPServer when
// omitted), namespace (optional; the instance's when omitted). Returns the
// object as stored afterwards.
func (h *TestToolsHandler) handlePatchCR(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	if h.instanceManager == nil || h.currentInstance == nil {
		return nil, fmt.Errorf("instance manager or current instance not available")
	}
	ref, err := objectRefArgs(args, true)
	if err != nil {
		return nil, err
	}
	patch, ok := args["patch"].(map[string]interface{})
	if !ok || len(patch) == 0 {
		return nil, fmt.Errorf("patch argument (a non-empty object) is required")
	}

	obj, err := h.instanceManager.PatchObject(ctx, h.currentInstance.ID, ref, patch)
	if err != nil {
		return nil, err
	}
	if h.debug {
		h.logger.Debug("Patched %s %s with %v\n", ref.kind, ref.name, patch)
	}
	return crResult(obj, fmt.Sprintf("Patched %s '%s'", crKind(obj, ref.kind), ref.name)), nil
}

// handleGetCR reads an object as the API server stores it -- metadata, spec
// or data, and the status muster wrote -- so a scenario can assert with
// json_path on status.state, labels or a spec field. args: name (required),
// kind (any kind the API server serves: MCPServer when omitted, ConfigMap,
// Lease, ProcedureRun, ...), namespace (optional; the instance's when
// omitted).
func (h *TestToolsHandler) handleGetCR(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	if h.instanceManager == nil || h.currentInstance == nil {
		return nil, fmt.Errorf("instance manager or current instance not available")
	}
	ref, err := objectRefArgs(args, true)
	if err != nil {
		return nil, err
	}

	index, routed, err := h.replicaArg(args)
	if err != nil {
		return nil, err
	}
	var obj map[string]interface{}
	if routed {
		obj, err = h.instanceManager.getObjectViaReplica(ctx, h.currentInstance.ID, ref, index)
	} else {
		obj, err = h.instanceManager.GetObject(ctx, h.currentInstance.ID, ref)
	}
	if err != nil {
		return nil, err
	}
	return crResult(obj, fmt.Sprintf("Read %s '%s'", crKind(obj, ref.kind), ref.name)), nil
}

// crKind names the kind of a stored object, falling back to what the caller
// asked for.
func crKind(obj map[string]interface{}, requested string) string {
	if kind, _ := obj["kind"].(string); kind != "" {
		return kind
	}
	if requested == "" {
		return kindMCPServer
	}
	return requested
}

// crResult flattens a stored object into the shape scenarios assert on:
// every top-level field as stored (apiVersion, metadata, spec or data, ...),
// status ({} when it has none) and metadata's name, namespace and labels at
// the top.
func crResult(obj map[string]interface{}, message string) map[string]interface{} {
	metadata, _ := obj[keyMetadata].(map[string]interface{})
	result := map[string]interface{}{}
	for key, value := range obj {
		result[key] = value
	}
	result[api.FieldSuccess] = true
	result[api.FieldMessage] = message
	result["kind"] = crKind(obj, "")
	result[keyMetadata] = metadata
	result["spec"] = obj["spec"]
	if status, ok := obj["status"]; ok {
		result["status"] = status
	} else {
		result["status"] = map[string]interface{}{}
	}
	if metadata != nil {
		result["name"] = metadata["name"]
		result[keyNamespace] = metadata[keyNamespace]
		if labels, ok := metadata["labels"]; ok {
			result["labels"] = labels
		}
	}
	return result
}
