package testing

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/giantswarm/muster/v5/internal/api"
)

const (
	// leaderLossTimeout bounds the wait for another replica to take the
	// Lease after its holder was killed: the harness's lease duration and a
	// few retries.
	leaderLossTimeout = 30 * time.Second
)

// leaderLoss is the sequence test_lose_leader runs, with its effects on the
// instance passed in, so the sequence is tested against a real API server
// whose Lease the test writes itself.
type leaderLoss struct {
	// lease names the Lease, for the errors.
	lease string
	// holder reads the Lease's holderIdentity; found is false without one.
	holder func(ctx context.Context) (holder string, found bool, err error)
	// kill SIGKILLs the replica that holds the Lease.
	kill func(ctx context.Context, replicaID string) error
	// restart brings the killed replica back.
	restart func(ctx context.Context, replicaID string) error
	// timeout bounds the wait for a new holder; poll is how often the Lease
	// is read meanwhile.
	timeout time.Duration
	poll    time.Duration
}

// run kills the holder, waits until another replica holds the Lease and
// brings the killed replica back, a follower now, the way a Deployment
// replaces a lost pod. The killed replica comes back even when no other
// takes over, so the instance keeps its replicas for the steps after.
func (l leaderLoss) run(ctx context.Context) (oldLeader, newLeader string, err error) {
	oldLeader, found, err := l.holder(ctx)
	if err != nil {
		return "", "", err
	}
	if !found {
		return "", "", fmt.Errorf("no Lease %s in the instance's namespace: muster elects no leader on it", l.lease)
	}
	if oldLeader == "" {
		return "", "", fmt.Errorf("nobody holds Lease %s", l.lease)
	}
	if err := l.kill(ctx, oldLeader); err != nil {
		return oldLeader, "", fmt.Errorf("killing the leader %s: %w", oldLeader, err)
	}
	newLeader, waitErr := l.awaitNewHolder(ctx, oldLeader)
	if err := l.restart(ctx, oldLeader); err != nil {
		return oldLeader, newLeader, errors.Join(waitErr, fmt.Errorf("bringing %s back: %w", oldLeader, err))
	}
	if waitErr != nil {
		return oldLeader, "", waitErr
	}
	return oldLeader, newLeader, nil
}

// awaitNewHolder waits until the Lease names a holder other than old.
func (l leaderLoss) awaitNewHolder(ctx context.Context, old string) (string, error) {
	deadline := time.NewTimer(l.timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(l.poll)
	defer ticker.Stop()
	stopped := "stopped waiting for another replica to take Lease " + l.lease
	var last string
	for {
		holder, found, err := l.holder(ctx)
		if err != nil {
			return "", leaseReadError(ctx, stopped, err)
		}
		if found && holder != "" && holder != old {
			return holder, nil
		}
		last = holder
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("%s: %w", stopped, ctx.Err())
		case <-deadline.C:
			return "", fmt.Errorf("no other replica took Lease %s within %s of killing %s (holder: %q)", l.lease, l.timeout, old, last)
		case <-ticker.C:
		}
	}
}

// LoseLeader runs test_lose_leader on instance: SIGKILL to the replica that
// holds lease, a wait until another replica holds it, and the killed replica
// started again on its ports and identity, ready when this returns.
func (m *musterInstanceManager) LoseLeader(ctx context.Context, instance *MusterInstance, lease string, logger TestLogger) (oldLeader, newLeader string, err error) {
	if _, err := m.requireKubernetes(instance.ID); err != nil {
		return "", "", err
	}
	var (
		index int
		view  *MusterInstance
		prior *InstanceLogs
	)
	loss := leaderLoss{
		lease: lease,
		holder: func(ctx context.Context) (string, bool, error) {
			return m.leaseHolder(ctx, instance.Namespace, lease)
		},
		kill: func(_ context.Context, holder string) error {
			i, ok := replicaIndexOf(instance, holder)
			if !ok {
				return fmt.Errorf("lease %s is held by %q, which is no replica of this instance (%v)", lease, holder, replicaNames(replicaViews(instance)))
			}
			if replicaCount(instance) < 2 {
				return fmt.Errorf("the instance runs one replica, so no other could take Lease %s: set pre_configuration.replicas", lease)
			}
			index, view = i, replicaView(instance, i)
			logs, err := m.stopReplicaProcess(view, logger, true)
			prior = logs
			return err
		},
		restart: func(ctx context.Context, _ string) error {
			err := m.startReplicaAgain(ctx, view, prior, logger)
			storeReplicaView(instance, index, view)
			return err
		},
		timeout: leaderLossTimeout,
		poll:    leasePollInterval,
	}
	return loss.run(ctx)
}

// handleLoseLeader takes the leader away: the replica holding the Lease is
// SIGKILLed (a lost node, an OOM kill), another replica takes the Lease, and
// the killed one comes back as a follower, the way a Deployment replaces a
// pod. The scenario's clients reconnect where their replica died.
//
// Args:
//   - lease: Optional. The Lease in the instance's namespace; "muster" when
//     omitted.
//
// Answers {old_leader, new_leader}: the holderIdentity before and after,
// the MUSTER_REPLICA_ID of a replica.
func (h *TestToolsHandler) handleLoseLeader(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	if h.instanceManager == nil || h.currentInstance == nil {
		return nil, fmt.Errorf("instance manager or current instance not available")
	}
	lease, present, err := stringArg(args, "lease")
	if err != nil {
		return nil, err
	}
	if !present || lease == "" {
		lease = DefaultLeaderLease
	}
	h.dropSideClients()
	oldLeader, newLeader, err := h.instanceManager.LoseLeader(ctx, h.currentInstance, lease, h.logger)
	if err != nil {
		return nil, err
	}
	if index, _ := replicaIndexOf(h.currentInstance, oldLeader); index == 0 {
		if _, err := h.reconnectClients(ctx); err != nil {
			return nil, err
		}
	}
	return map[string]interface{}{
		api.FieldSuccess: true,
		api.FieldMessage: fmt.Sprintf("Killed the leader %s; %s holds Lease %s now and %s is back as a follower", oldLeader, newLeader, lease, oldLeader),
		"lease":          lease,
		"old_leader":     oldLeader,
		"new_leader":     newLeader,
	}, nil
}
