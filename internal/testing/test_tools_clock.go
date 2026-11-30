package testing

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/giantswarm/muster/v5/internal/api"
	"github.com/giantswarm/muster/v5/internal/clock"
	"github.com/giantswarm/muster/v5/internal/testing/mock"
)

const maxClockLandings = 5000

// handleAdvanceClock publishes each landing to the mocks before waking replicas.
func (h *TestToolsHandler) handleAdvanceClock(ctx context.Context, args map[string]interface{}) (interface{}, error) {
	duration, err := clockDuration(args, "duration")
	if err != nil {
		return nil, err
	}
	step := duration
	_, stepped := args["step"]
	if stepped {
		step, err = clockDuration(args, "step")
		if err != nil {
			return nil, err
		}
	}
	// Round up without adding step to a possibly maximal duration.
	count := 1 + int64((duration-1)/step)
	if count > maxClockLandings {
		return nil, fmt.Errorf("clock advance requires %d landings (limit %d)", count, maxClockLandings)
	}
	instance := h.currentInstance
	if h.instanceManager == nil || instance == nil {
		return nil, fmt.Errorf("instance manager or current instance not available")
	}
	sockets, err := replicaClockSockets(instance)
	if err != nil {
		return nil, err
	}
	offset := instance.ClockOffset
	if _, err := checkReplicaClocks(sockets, offset, 0); err != nil {
		return nil, fmt.Errorf("checking replica clocks before advance: %w", err)
	}
	if duration > math.MaxInt64-offset {
		return nil, fmt.Errorf("duration %s would overflow clock offset %s", duration, offset)
	}

	recorder := h.instanceManager.scenarioClockFor(instance.ID, instance.ClockStart)
	oauth := make(map[string]mock.Advancer)
	for name := range instance.MockOAuthServers {
		if server := h.instanceManager.GetMockOAuthServer(instance.ID, name); server != nil {
			if advancer, ok := server.GetClock().(mock.Advancer); ok {
				oauth[name] = advancer
			}
		}
	}
	recordOffset := func(total time.Duration) {
		delta := total - instance.ClockOffset
		instance.ClockOffset = total
		recorder.setOffset(total)
		for _, server := range oauth {
			server.Advance(delta)
		}
	}
	target := offset + duration
	landings, err := advanceScenarioClock(ctx, sockets, offset, target, step, stepped, recordOffset)
	if err != nil {
		return nil, fmt.Errorf("%d/%d landings reached by all replicas, scenario offset %s (%s remaining): %w",
			landings, count, instance.ClockOffset, max(0, target-instance.ClockOffset), err)
	}
	replicaOffsets := make(map[string]any, len(sockets))
	for name := range sockets {
		replicaOffsets[name] = target.String()
	}

	advanced := slices.AppendSeq([]string{}, maps.Keys(oauth))
	slices.Sort(advanced)
	if h.debug {
		h.logger.Debug("🕐 Advanced the clock by %s (offset now %s; OAuth servers: %v)\n", duration, instance.ClockOffset, advanced)
	}
	return map[string]interface{}{
		api.FieldSuccess:         true,
		api.FieldMessage:         fmt.Sprintf("Advanced the clock by %s (offset now %s)", duration, instance.ClockOffset),
		"advanced_by":            duration.String(),
		"landings":               landings,
		"replica_offsets":        replicaOffsets,
		"offset":                 instance.ClockOffset.String(),
		"oauth_servers_advanced": advanced,
	}, nil
}

func clockDuration(args map[string]interface{}, key string) (time.Duration, error) {
	raw, present := args[key]
	if !present {
		return 0, fmt.Errorf("%s argument is required as a Go duration string (e.g. '1m')", key)
	}
	value, ok := raw.(string)
	if !ok || value == "" {
		return 0, fmt.Errorf("%s must be a positive duration (e.g. '1m')", key)
	}
	d, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("invalid %s: %w", key, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration, got %s", key, d)
	}
	return d, nil
}

// advanceScenarioClock counts a landing once all replicas have reached it,
// even if the subsequent idle check fails.
func advanceScenarioClock(ctx context.Context, sockets map[string]string, offset, target, step time.Duration, stepped bool, recordOffset func(time.Duration)) (int, error) {
	landings := 0
	for offset < target {
		if err := ctx.Err(); err != nil {
			return landings, err
		}
		delta := min(step, target-offset)
		landing := offset + delta
		recordOffset(landing)
		offsets, err := checkReplicaClocks(sockets, landing, delta)
		if err != nil {
			// A lost reply may follow a successful advance. Restore the mocks
			// only when every replica confirms the same offset. On a split
			// they keep the published time that callbacks may have observed.
			if observed, ok := offsets.common(len(sockets)); ok {
				recordOffset(observed)
				if observed == landing {
					landings++
				}
			}
			return landings, err
		}
		landings++
		offset = landing
		if stepped {
			if _, err := waitIdle(ctx, sockets, defaultWaitIdleTimeout, idleConfirmInterval); err != nil {
				return landings, fmt.Errorf("waiting for idle at replica offsets %v: %w", offsets, err)
			}
		}
	}
	return landings, nil
}

// replicaClockOffsets contains the last confirmed offset of each reachable replica.
type replicaClockOffsets map[string]time.Duration

func (offsets replicaClockOffsets) common(count int) (time.Duration, bool) {
	if len(offsets) != count || count == 0 {
		return 0, false
	}
	var common time.Duration
	first := true
	for _, offset := range offsets {
		if !first && offset != common {
			return 0, false
		}
		common = offset
		first = false
	}
	return common, true
}

// checkReplicaClocks verifies the expected offset on every replica. A positive
// delta advances each one first. If an advance fails, ask for its actual offset
// without risking a second advance. Always finish the round before returning.
func checkReplicaClocks(sockets map[string]string, want, delta time.Duration) (replicaClockOffsets, error) {
	offsets := make(replicaClockOffsets, len(sockets))
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(sockets)) {
		socket := sockets[name]
		var offset time.Duration
		var err error
		if delta > 0 {
			offset, err = clock.RemoteAdvance(socket, delta)
			if err != nil {
				errs = append(errs, fmt.Errorf("advancing %s: %w", name, err))
			}
		}
		if delta == 0 || err != nil {
			offset, err = clock.RemoteOffset(socket)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s offset unknown (muster serve exposes no controllable clock): %w", name, err))
				continue
			}
		}
		offsets[name] = offset
		if offset != want {
			errs = append(errs, fmt.Errorf("%s at %s, expected %s", name, offset, want))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return offsets, fmt.Errorf("replica offsets %v: %w", offsets, err)
	}
	return offsets, nil
}
