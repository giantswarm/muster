package testing

import (
	"context"
	"fmt"
	"time"
)

// replicaArg reads an optional replica argument: the index of a replica of
// the current instance. present is false when args has none.
func (h *TestToolsHandler) replicaArg(args map[string]interface{}) (index int, present bool, err error) {
	raw, ok := args["replica"]
	if !ok || raw == nil {
		return 0, false, nil
	}
	switch v := raw.(type) {
	case int:
		index = v
	case int64:
		index = int(v)
	case float64:
		if v != float64(int(v)) {
			return 0, true, fmt.Errorf("replica must be a whole number, got %v", v)
		}
		index = int(v)
	default:
		return 0, true, fmt.Errorf("replica must be a number, got %T", raw)
	}
	if count := replicaCount(h.currentInstance); index < 0 || index >= count {
		return 0, true, fmt.Errorf("replica %d is out of range: the instance runs %d (pre_configuration.replicas)", index, count)
	}
	return index, true, nil
}

// replicaTarget returns the view of the replica the replica argument names,
// the instance itself (replica 0) without one.
func (h *TestToolsHandler) replicaTarget(args map[string]interface{}) (*MusterInstance, error) {
	index, _, err := h.replicaArg(args)
	if err != nil {
		return nil, err
	}
	return replicaView(h.currentInstance, index), nil
}

// ClientForReplica returns the connection the current user's calls to
// replica index go through: the current client for replica 0, and for a
// further replica a client of its own, connected on first use with the
// bearer the current user's client presents -- the same session to muster,
// whichever replica serves it, as behind a Service.
func (h *TestToolsHandler) ClientForReplica(ctx context.Context, index int) (MCPTestClient, error) {
	current := h.GetCurrentClient()
	if index == 0 {
		return current, nil
	}
	if h.currentInstance == nil {
		return nil, fmt.Errorf("no muster instance")
	}
	if count := replicaCount(h.currentInstance); index < 0 || index >= count {
		return nil, fmt.Errorf("replica %d is out of range: the instance runs %d (pre_configuration.replicas)", index, count)
	}
	key := fmt.Sprintf("%s#%d", h.GetCurrentUserName(), index)
	if client := h.replicaClients[key]; client != nil {
		return client, nil
	}
	token := ""
	if current != nil {
		token = current.AccessToken()
	}
	endpoint := replicaView(h.currentInstance, index).Endpoint
	client := NewMCPTestClientWithLogger(h.debug, h.logger)
	var err error
	if token != "" {
		err = client.ConnectWithAuth(ctx, endpoint, token)
	} else {
		err = client.Connect(ctx, endpoint)
	}
	if err != nil {
		return nil, fmt.Errorf("connecting to %s at %s: %w", replicaName(index), endpoint, err)
	}
	if h.replicaClients == nil {
		h.replicaClients = make(map[string]MCPTestClient)
	}
	h.replicaClients[key] = client
	return client, nil
}

// dropReplicaClients closes every replica connection; the next step that
// names a replica connects again, to wherever that replica serves now.
func (h *TestToolsHandler) dropReplicaClients() {
	for key, client := range h.replicaClients {
		if client != nil {
			_ = client.Close()
		}
		delete(h.replicaClients, key)
	}
}

// replicaNames lists the MUSTER_REPLICA_IDs of views, or their process keys
// where they have none (filesystem mode).
func replicaNames(views []*MusterInstance) []string {
	names := make([]string, len(views))
	for i, view := range views {
		names[i] = view.ReplicaID
		if names[i] == "" {
			names[i] = replicaName(i)
		}
	}
	return names
}

// advanceReplicaClocks moves the clock of every replica of instance forward
// through advance (the control socket's advance verb) and returns the total
// offset, which every replica must agree on: they started on the same frozen
// instant and offset.
func advanceReplicaClocks(instance *MusterInstance, advance func(socket string) (time.Duration, error)) (time.Duration, error) {
	views := replicaViews(instance)
	names := replicaNames(views)
	var total time.Duration
	for i, view := range views {
		if view.ClockSocketPath == "" {
			return 0, fmt.Errorf("%s of instance %s has no clock control socket", names[i], instance.ID)
		}
		t, err := advance(view.ClockSocketPath)
		if err != nil {
			return 0, fmt.Errorf("%s: %w", names[i], err)
		}
		if i > 0 && t != total {
			return 0, fmt.Errorf("the replicas' clocks disagree after the advance: %s at %s, %s at %s", names[0], total, names[i], t)
		}
		total = t
	}
	return total, nil
}
