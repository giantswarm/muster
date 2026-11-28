package testing

import (
	"context"
	"fmt"
	"sort"

	"github.com/giantswarm/muster/v5/internal/api"
)

// handleRestartInstance restarts the scenario's muster serve process while the
// Valkey stand-in and the mock servers keep running, then reconnects every
// client the scenario holds with the bearer it held. The same bearer is the
// same session to muster, so the steps after this one act as the sessions
// that lived through a rollout -- without a new sign-in.
//
// Args:
//   - crash: Optional. true SIGKILLs the process instead of stopping it
//     gracefully (SIGTERM): a force-deleted pod, whose shutdown drains and
//     flushes nothing.
func (h *TestToolsHandler) handleRestartInstance(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	if h.instanceManager == nil || h.currentInstance == nil {
		return nil, fmt.Errorf("instance manager or current instance not available")
	}
	crash := false
	if raw, present := args["crash"]; present {
		value, ok := raw.(bool)
		if !ok {
			return nil, fmt.Errorf("crash must be a boolean, got %T", raw)
		}
		crash = value
	}
	pidBefore := 0
	if h.currentInstance.Process != nil {
		pidBefore = h.currentInstance.Process.Pid
	}

	// The replicas' connections go with their processes.
	h.dropReplicaClients()
	if err := h.instanceManager.restartInstance(ctx, h.currentInstance, h.logger, crash); err != nil {
		return nil, fmt.Errorf("restart failed: %w", err)
	}

	reconnected, err := h.reconnectClients(ctx)
	if err != nil {
		return nil, err
	}

	pidAfter := 0
	if h.currentInstance.Process != nil {
		pidAfter = h.currentInstance.Process.Pid
	}
	how := "Restarted"
	if crash {
		how = "Killed (SIGKILL) and restarted"
	}
	return map[string]interface{}{
		api.FieldSuccess:    true,
		api.FieldMessage:    fmt.Sprintf("%s muster serve (PID %d -> %d); reconnected %d client(s)", how, pidBefore, pidAfter, len(reconnected)),
		"pid_before":        pidBefore,
		"pid_after":         pidAfter,
		"crash":             crash,
		"reconnected_users": reconnected,
		"replicas":          replicaNames(replicaViews(h.currentInstance)),
	}, nil
}

// reconnectClients replaces every user client with a fresh connection to the
// restarted instance, presenting the bearer the old client presented. The
// current user's client stays the current one.
func (h *TestToolsHandler) reconnectClients(ctx context.Context) ([]string, error) {
	// The default user's live client is h.mcpClient while it is the current
	// user (test_muster_auth_login replaces it there); the map entry is what
	// as_user switches leave behind.
	if h.currentUser == defaultTestUser && h.mcpClient != nil {
		h.userClients[defaultTestUser] = h.mcpClient
	}

	names := make([]string, 0, len(h.userClients))
	for name := range h.userClients {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		old := h.userClients[name]
		token := ""
		if old != nil {
			token = old.AccessToken()
			_ = old.Close()
		}
		fresh := NewMCPTestClientWithLogger(h.debug, h.logger)
		var err error
		if token != "" {
			err = fresh.ConnectWithAuth(ctx, h.currentInstance.Endpoint, token)
		} else {
			err = fresh.Connect(ctx, h.currentInstance.Endpoint)
		}
		if err != nil {
			return nil, fmt.Errorf("reconnecting user %q after restart: %w", name, err)
		}
		h.userClients[name] = fresh
		if h.debug {
			h.logger.Debug("🔌 Reconnected user %s to the restarted instance\n", name)
		}
	}

	current := h.userClients[h.GetCurrentUserName()]
	if current == nil {
		current = h.userClients[defaultTestUser]
	}
	h.mcpClient = current
	return names, nil
}

// handleStopValkey takes the instance's Valkey stand-in off its port, data
// kept: the outage of a Valkey pod being rescheduled while muster keeps
// running.
func (h *TestToolsHandler) handleStopValkey(_ context.Context, _ map[string]interface{}) (interface{}, error) {
	if h.instanceManager == nil || h.currentInstance == nil {
		return nil, fmt.Errorf("instance manager or current instance not available")
	}
	if err := h.instanceManager.StopValkey(h.currentInstance.ID); err != nil {
		return nil, err
	}
	return map[string]interface{}{
		api.FieldSuccess: true,
		api.FieldMessage: "Stopped valkey; its data is kept for test_start_valkey",
	}, nil
}

// handleStartValkey brings the instance's Valkey stand-in back on its port
// with the data it had.
func (h *TestToolsHandler) handleStartValkey(_ context.Context, _ map[string]interface{}) (interface{}, error) {
	if h.instanceManager == nil || h.currentInstance == nil {
		return nil, fmt.Errorf("instance manager or current instance not available")
	}
	if err := h.instanceManager.StartValkey(h.currentInstance.ID); err != nil {
		return nil, err
	}
	return map[string]interface{}{
		api.FieldSuccess: true,
		api.FieldMessage: "Started valkey again on its port",
	}, nil
}
