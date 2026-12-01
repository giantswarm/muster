package workflow

import (
	"encoding/json"
	"time"

	"github.com/giantswarm/muster/v5/internal/api"
)

// stepProgress is how far a wait, repeat or workflow step got before it made
// its run wait. Only the fields of its kind are set.
type stepProgress struct {
	// A wait: when it began, its deadline, the checks it made, when it
	// checks next, and the last signal event it saw at its last check.
	Since     *time.Time `json:"since,omitempty"`
	Deadline  *time.Time `json:"deadline,omitempty"`
	Checks    int        `json:"checks,omitempty"`
	NextCheck *time.Time `json:"nextCheck,omitempty"`
	SignalSeq int64      `json:"signalSeq,omitempty"`

	// A wait on an event: the subscription it uses, and the last
	// delivered run event it looked at.
	Subscription string `json:"subscription,omitempty"`
	DeliverySeq  int64  `json:"deliverySeq,omitempty"`

	// A workflow step: the child run it started.
	Child string `json:"child,omitempty"`

	// A repeat: its round (from 1), the index of the body step running
	// and that step's own progress.
	Round int           `json:"round,omitempty"`
	Body  int           `json:"body,omitempty"`
	Inner *stepProgress `json:"inner,omitempty"`
}

// runSignal is the latest signal of a name a run read.
type runSignal struct {
	Data interface{} `json:"data,omitempty"`
	At   time.Time   `json:"at"`
	// Seq is the sequence number of the run event that carried it.
	Seq int64 `json:"seq"`
}

// signalValues are the run's signals as templates see them:
// .signals.<name> is {data, at}. The map is the state's own: signals read
// later land in it, so every execution context sharing it sees them.
func (st *runState) signalValues() map[string]interface{} {
	if st.signalView == nil {
		st.signalView = make(map[string]interface{}, len(st.Signals))
		for name, s := range st.Signals {
			st.signalView[name] = signalValue(s)
		}
	}
	return st.signalView
}

func signalValue(s runSignal) map[string]interface{} {
	return map[string]interface{}{"data": s.Data, "at": s.At.Format(time.RFC3339Nano)}
}

// addSignal keeps a signal the run read from its event: name and data, sent
// at, as the event of sequence number seq.
func (st *runState) addSignal(raw json.RawMessage, at time.Time, seq int64) {
	var payload struct {
		Name string      `json:"name"`
		Data interface{} `json:"data"`
	}
	if json.Unmarshal(raw, &payload) == nil && payload.Name != "" {
		if st.Signals == nil {
			st.Signals = map[string]runSignal{}
		}
		st.Signals[payload.Name] = runSignal{Data: payload.Data, At: at, Seq: seq}
		if st.signalView != nil {
			st.signalView[payload.Name] = signalValue(st.Signals[payload.Name])
		}
	}
	st.SignalSeq = max(st.SignalSeq, seq)
}

// untakenSignal reports whether a signal of name arrived that no wait took.
func (st *runState) untakenSignal(name string) bool {
	s, ok := st.Signals[name]
	return ok && s.Seq > st.Taken[name]
}

// takeSignal marks the latest signal of name as taken by a wait.
func (st *runState) takeSignal(name string) {
	s, ok := st.Signals[name]
	if !ok {
		return
	}
	if st.Taken == nil {
		st.Taken = map[string]int64{}
	}
	st.Taken[name] = s.Seq
}

// suspension is how a step made its run wait: what the run waits for, and
// when it is due again (nil: only a signal, a child's end or a cancel wakes
// it).
type suspension struct {
	wait   api.WorkflowRunWait
	wakeAt *time.Time
}

// inStep qualifies the waiting step by the repeat it is in.
func (s *suspension) inStep(repeatID string) *suspension {
	s.wait.Step = repeatID + "." + s.wait.Step
	return s
}

// subscriptions are the subscriptions whose occurrences the run receives:
// its cancelWhen's and that of the wait on an event it is in.
func (st *runState) subscriptions() []string {
	var ids []string
	if st.CancelSubscription != "" {
		ids = append(ids, st.CancelSubscription)
	}
	for p := st.Progress; p != nil; p = p.Inner {
		if p.Subscription != "" && p.Subscription != st.CancelSubscription {
			ids = append(ids, p.Subscription)
		}
	}
	return ids
}

// eventWait is the progress of the wait on an event the run is in, nil for
// none.
func (st *runState) eventWait() *stepProgress {
	for p := st.Progress; p != nil; p = p.Inner {
		if p.Subscription != "" {
			return p
		}
	}
	return nil
}
