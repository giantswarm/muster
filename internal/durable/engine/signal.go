package engine

import (
	"encoding/json"
	"fmt"
	"regexp"
	"time"

	"github.com/giantswarm/muster/v5/internal/durable/history"
	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// MaxSignalBytes is the maximum JSON-encoded value of one named signal.
const MaxSignalBytes = 4096

var signalName = regexp.MustCompile("^[A-Za-z_][A-Za-z_0-9]{0,62}$")

// Signal records the latest value and the history row in one checkpoint.
// The caller persists it with the run's resource version.
func Signal(run Run, name string, value any, now time.Time) (v1.ProcedureRunStatus, error) {
	st := run.Status
	if st.Ended {
		return st, fmt.Errorf("run has ended")
	}
	if !signalName.MatchString(name) {
		return st, fmt.Errorf("signal name must be an identifier of 1 to 63 characters")
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return st, fmt.Errorf("signal value: %w", err)
	}
	if len(raw) > MaxSignalBytes {
		return st, fmt.Errorf("signal value exceeds %d JSON bytes", MaxSignalBytes)
	}
	var values map[string]json.RawMessage
	if st.Signals != nil && len(st.Signals.Raw) > 0 {
		if err := json.Unmarshal(st.Signals.Raw, &values); err != nil {
			return st, fmt.Errorf("read stored signals: %w", err)
		}
	}
	if values == nil {
		values = make(map[string]json.RawMessage)
	}
	values[name] = json.RawMessage(raw)
	signals := encodeJSON(values)
	if len(signals.Raw) > 64<<10 {
		return st, fmt.Errorf("stored signals exceed 64 KiB")
	}
	// Put backpressure on writers if history is unavailable.
	if len(st.PendingHistory) >= 64 {
		return st, fmt.Errorf("waiting for pending run history to flush")
	}
	r := runner{run: copyRun(run), now: now}
	r.run.Status.Signals = signals
	r.record(v1.ProcedureRunHistoryEntry{Kind: string(history.KindSignalled), State: st.State, Arguments: encodeJSON(map[string]any{"name": name, "value": json.RawMessage(raw)})})
	return r.run.Status, nil
}
