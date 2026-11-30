package engine

import (
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/giantswarm/muster/v5/internal/durable/expr"
	"github.com/giantswarm/muster/v5/internal/durable/history"
	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// QueryKey identifies the read that produced a named observation.
func (a Action) QueryKey() string { return digest([]any{a.Tool, a.Args}) }

// ExpireSources drops answers whose evaluated arguments changed, including
// when an input became unknown. Persist this before making dependent reads.
func ExpireSources(rev *Revision, run Run, actions []Action, now time.Time) (v1.ProcedureRunStatus, bool) {
	keys := map[string]string{}
	for _, a := range actions {
		if a.task == "" {
			keys[a.Step] = a.QueryKey()
		}
	}
	var expired []string
	for name, key := range run.Status.SourceKeys {
		if key != keys[name] {
			expired = append(expired, name)
		}
	}
	if len(expired) == 0 {
		return run.Status, false
	}
	slices.Sort(expired)
	r := runner{rev: rev, run: copyRun(run), now: now}
	st := &r.run.Status
	answers := decodeResults(st.Observations)
	for _, name := range expired {
		delete(answers, name)
		delete(st.SourceKeys, name)
		r.record(v1.ProcedureRunHistoryEntry{Kind: "unobserved", State: st.State, Step: name})
	}
	st.Observations = encodeJSON(answers)
	return *st, true
}

// Sources lists the named reads and task follows for this run.
func Sources(rev *Revision, run Run) ([]Action, error) {
	var actions []Action
	if (&runner{rev: rev, run: run}).awaitsQueue() {
		// A run waiting in its Queue reads nothing until it is admitted.
		return nil, nil
	}
	values := activation(rev, run)
	state := rev.states[run.Status.State]
	if state == nil {
		return nil, nil
	}
	names := state.sources
	if run.Status.Leaving != nil {
		names = nil
		if run.Status.CancelReason != "" {
			names = rev.cleanupSources
		}
	}
	for _, name := range names {
		s := rev.sources[name]
		args, err := s.args.Render(values)
		if errors.Is(err, expr.ErrUnknown) {
			continue
		}
		if err != nil {
			return nil, err
		}
		actions = append(actions, Action{Step: name, Tool: s.observe, Args: args.(map[string]any)})
	}
	if run.Status.Leaving != nil {
		return actions, nil
	}
	r := runner{rev: rev, run: run}
	for _, id := range slices.Sorted(maps.Keys(run.Status.Tasks)) {
		task := run.Status.Tasks[id]
		a := Action{Step: id, Tool: task.Follow, Args: map[string]any{"handle": task.Handle}, task: id, operation: r.stepByID(task.ResultID)}
		if !readRefused(&run.Status, a) {
			actions = append(actions, a)
		}
	}
	return actions, nil
}

// Shared says whether other readers may share the action's reading: a named
// observation's or a wait's own observe's, not the follow of a task the run
// started or the answer to a question it asked.
func (a Action) Shared() bool {
	return a.task == "" && (a.operation == nil || a.operation.def.Ask == "")
}

// PollCap bounds how long a follow may wait for its next poll: a task's
// maxSilence, so a silent heartbeat is seen in time. Zero for no bound.
func (a Action) PollCap() time.Duration {
	if a.task == "" || a.operation == nil {
		return 0
	}
	return a.operation.silence
}

// SourceReading folds a changed reading into the checkpoint.
func SourceReading(rev *Revision, run Run, a Action, answer map[string]any, now time.Time) v1.ProcedureRunStatus {
	r := runner{rev: rev, run: copyRun(run), now: now}
	st := &r.run.Status
	observed := decodeResults(st.Observations)
	if a.task != "" {
		readAnswered(st, a)
		task := st.Tasks[a.task]
		resultID := task.ResultID
		if resultID == "" {
			resultID = a.task
		}
		observed = decodeResults(st.Results)
		if task.Element != nil {
			values, _ := observed[resultID].([]any)
			if st.Iteration != nil {
				values = decodeList(st.Iteration.Answers)
			}
			observed = map[string]any{}
			if *task.Element < len(values) {
				observed[a.Step] = values[*task.Element]
			}
		}
		answer = maps.Clone(answer)
		if answer == nil {
			answer = map[string]any{}
		}
		answer["handle"] = st.Tasks[a.task].Handle
	}
	// A follow's or a named source's answer is compared with what the run
	// would keep of it, so an answer kept as too large is the same note on
	// every poll.
	var (
		same    any = answer
		reading keptResult
	)
	switch {
	case a.task == "":
		reading = r.keptObservation(a.Step, answer)
		same = normalise(reading.value)
	case st.Tasks[a.task].Element == nil:
		same = normalise(r.kept(a.Step, answer).value)
	}
	if old, ok := observed[a.Step]; ok && (a.task == "" || st.Tasks[a.task].Observed) && digest(old) == digest(same) {
		return *st
	}
	if a.task != "" {
		task := st.Tasks[a.task]
		task.Observed = true
		st.Tasks[a.task] = task
		if task.Element == nil {
			r.keepResult(a.Step, answer)
		} else {
			if st.Iteration != nil && st.Step < len(rev.states[st.State].steps) && rev.states[st.State].steps[st.Step].id == task.ResultID {
				values := decodeList(st.Iteration.Answers)
				if *task.Element < len(values) {
					values[*task.Element] = answer
					st.Iteration.Answers = encodeJSON(values)
				}
			} else {
				values, _ := decodeResults(st.Results)[task.ResultID].([]any)
				if *task.Element < len(values) {
					values[*task.Element] = answer
					r.keepResult(task.ResultID, values)
				}
			}
		}
		if answer["ended"] == true {
			delete(st.Tasks, a.task)
		}
	} else {
		r.recordTooLarge(a.Step, observed[a.Step], reading)
		observed[a.Step] = reading.value
		if st.SourceKeys == nil {
			st.SourceKeys = map[string]string{}
		}
		st.SourceKeys[a.Step] = a.QueryKey()
		st.Observations = encodeJSON(observed)
	}
	r.record(v1.ProcedureRunHistoryEntry{Kind: string(history.KindObserved), State: st.State, Tool: a.Tool, Step: a.Step, Principal: a.Principal, Arguments: encodeJSON(answer)})
	if st.Wait != nil {
		at := r.at()
		st.Wait.ObservedAt = &at
	}
	return *st
}
