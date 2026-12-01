package runstore

import (
	"fmt"
	"strings"
	"time"
)

// Limit is a concurrency limit a run counts against while it is open and
// admitted: at most Max open, admitted runs of one workflow in one namespace
// share Key.
type Limit struct {
	// Key is the limit's rendered key, prefixed with the limit's index in
	// the workflow's concurrency ("0:alice"), so two limits whose keys
	// render alike stay apart.
	Key string `json:"key"`
	Max int    `json:"max"`
}

// Admission: a queued run with limits is admitted when it is created, and
// whenever an admitted run of its workflow that shares one of its keys
// ends, if each of its limits has room then; until then it is held, and no
// replica claims it. Held runs are admitted oldest first, at most
// admitBatch per ended run, and are due at once.
const admitBatch = 100

// heldReason says which limit holds a run back: "concurrency alice 2/2".
func heldReason(l Limit, admitted int) string {
	_, key, _ := strings.Cut(l.Key, ":")
	return fmt.Sprintf("concurrency %s %d/%d", key, admitted, l.Max)
}

// limitKey is how the stores index a run's limit: qualified by its namespace
// and workflow.
func limitKey(namespace, workflow, key string) string {
	return namespace + "/" + workflow + "/" + key
}

// limitKeys are the qualified keys of run's limits, nil without any.
func limitKeys(run *Run) []string {
	if len(run.Limits) == 0 {
		return nil
	}
	keys := make([]string, len(run.Limits))
	for i, l := range run.Limits {
		keys[i] = limitKey(run.Namespace, run.Workflow, l.Key)
	}
	return keys
}

// admits decides a run's admission: the reason the first limit without room
// holds it, "" when every limit has room. admitted counts the open,
// admitted runs of a qualified key.
func admits(run *Run, admitted func(key string) (int, error)) (string, error) {
	for _, l := range run.Limits {
		n, err := admitted(limitKey(run.Namespace, run.Workflow, l.Key))
		if err != nil {
			return "", err
		}
		if n >= l.Max {
			return heldReason(l, n), nil
		}
	}
	return "", nil
}

// heldEvent is the event of a run a limit holds back since at.
func heldEvent(run *Run, at time.Time) Event {
	data, _ := Cap(map[string]string{"reason": run.Held})
	return Event{RunID: run.ID, Namespace: run.Namespace, Workflow: run.Workflow, Type: EventHeld, At: at, Data: data}
}

// sharesKey reports whether run has one of keys (qualified).
func sharesKey(run *Run, keys []string) bool {
	for _, k := range limitKeys(run) {
		for _, released := range keys {
			if k == released {
				return true
			}
		}
	}
	return false
}

// eventTime is when a change of run happened, for an event a store adds to
// it: that of the change's first event, else the run's wake time, else its
// creation.
func eventTime(events []Event, run *Run) time.Time {
	switch {
	case len(events) > 0:
		return events[0].At
	case run.WakeAt != nil:
		return *run.WakeAt
	default:
		return run.CreatedAt
	}
}

// needsAdmission reports whether a run is to be admitted or held: a queued
// run with limits.
func needsAdmission(run *Run) bool {
	return run.Status == StatusQueued && len(run.Limits) > 0
}

// releases reports whether a change of a run from before to after frees
// room in its limits: an admitted run with limits that ends.
func releases(before, after *Run) bool {
	return len(before.Limits) > 0 && before.Held == "" && !before.Status.Ended() && after.Status.Ended()
}
