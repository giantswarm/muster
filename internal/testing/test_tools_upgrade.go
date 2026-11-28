package testing

import (
	"context"
	"fmt"

	"github.com/giantswarm/muster/v5/internal/api"
)

// handleUpgradeInstance rolls the instance onto the binary under test: a
// scenario started on pre_configuration.upgrade_from (self: the checkout
// stamped with a lower version; previous: muster test --upgrade-from) has
// each replica replaced, one at a time, by a process of the binary under
// test that is ready before the old one stops. The replaced processes serve
// on new ports with the identity <id>-upgraded; the scenario's clients
// reconnect to them with the bearers they held.
//
// Answers {upgraded: [{replica, now, pid_before, pid_after}], from_version,
// to_version}.
func (h *TestToolsHandler) handleUpgradeInstance(ctx context.Context, _ map[string]interface{}) (interface{}, error) {
	if h.instanceManager == nil || h.currentInstance == nil {
		return nil, fmt.Errorf("instance manager or current instance not available")
	}
	fromVersion := ""
	if from := h.currentInstance.ServeBinaryPath; from != "" {
		fromVersion = serveBinaryVersion(from)
	}
	h.dropReplicaClients()
	steps, err := h.instanceManager.UpgradeInstance(ctx, h.currentInstance, h.logger)
	if err != nil {
		return nil, err
	}
	if _, err := h.reconnectClients(ctx); err != nil {
		return nil, err
	}
	underTest, err := h.instanceManager.ServeBinary()
	if err != nil {
		return nil, err
	}
	upgraded := make([]interface{}, 0, len(steps))
	names := replicaNames(replicaViews(h.currentInstance))
	for i, step := range steps {
		from, to := step.from, step.to
		if from == "" {
			from, to = replicaName(i), names[i]
		}
		upgraded = append(upgraded, map[string]interface{}{
			"replica":    from,
			"now":        to,
			"pid_before": step.pidBefore,
			"pid_after":  step.pidAt,
		})
	}
	return map[string]interface{}{
		api.FieldSuccess: true,
		api.FieldMessage: fmt.Sprintf("Upgraded %d replica(s) from %s to %s, one at a time", len(steps), fromVersion, underTest.Version),
		"upgraded":       upgraded,
		"from_version":   fromVersion,
		"to_version":     underTest.Version,
	}, nil
}
