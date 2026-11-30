package engine

import (
	"slices"
	"time"

	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// ChildCreated checkpoints a child only after Kubernetes confirms its identity.
func ChildCreated(rev *Revision, run Run, a Action, name string, now time.Time) v1.ProcedureRunStatus {
	r := runner{rev: rev, run: copyRun(run), now: now}
	st := &r.run.Status
	if st.Children == nil {
		st.Children = map[string][]string{}
	}
	if st.ChildNames == nil {
		st.ChildNames = map[string]string{}
	}
	st.ChildNames[a.ChildKey] = name
	if !slices.Contains(st.Children[a.Step], name) {
		st.Children[a.Step] = append(st.Children[a.Step], name)
		r.record(v1.ProcedureRunHistoryEntry{Kind: "child", Step: a.Step, State: st.State, Outcome: name})
	}
	return *st
}

// ChildViews updates the ordered results of a fan-out when a child changes.
func ChildViews(rev *Revision, run Run, id string, views []any, now time.Time) v1.ProcedureRunStatus {
	r := runner{rev: rev, run: copyRun(run), now: now}
	old := decodeResults(run.Status.Results)[id]
	// Nested CRD values marshal in Go field order, while a status read from
	// Kubernetes uses JSON object order. Compare the decoded representation.
	// Compare what the run would keep, so views kept as too large are the
	// same note on every sync.
	k := r.keptWithin(id, normalise(views), maxResultsBytes)
	if digest(old) != digest(normalise(k.value)) {
		if k.limit == "step" {
			r.bug("ExpressionError", "child views exceed the result size limit")
			return r.run.Status
		}
		r.keep(id, k)
		r.record(v1.ProcedureRunHistoryEntry{Kind: "childUpdated", Step: id, State: run.Status.State})
	}
	return r.run.Status
}

// ChildrenCancelled releases the parent's child list after cancellation was requested.
func ChildrenCancelled(rev *Revision, run Run, now time.Time) v1.ProcedureRunStatus {
	r := runner{rev: rev, run: copyRun(run), now: now}
	r.run.Status.Children = nil
	r.run.Status.ChildNames = nil
	r.record(v1.ProcedureRunHistoryEntry{Kind: "childrenCancelled", State: run.Status.State})
	return r.run.Status
}

// SharedDeadline handles a wait on named sources after their final successful reads.
func SharedDeadline(rev *Revision, run Run, now time.Time) v1.ProcedureRunStatus {
	st := run.Status
	if st.Wait == nil || st.Leaving != nil || now.Before(st.Wait.Deadline.Time) {
		return st
	}
	state := rev.states[st.State]
	if state == nil || st.Step < 0 || st.Step >= len(state.steps) {
		return st
	}
	s := state.steps[st.Step]
	if !s.isWait() || s.observe != "" || s.sample != nil && !st.Wait.Sampled {
		return st
	}
	r := runner{rev: rev, run: copyRun(run), now: now}
	// An interrupt or a newly satisfied wait takes precedence over the deadline.
	a := r.plan()
	if a.Kind != None || r.run.Status.Wait == nil || r.run.Status.HistorySeq != st.HistorySeq {
		return r.run.Status
	}
	values := activation(rev, r.run)
	if s.each != nil {
		if items, _, err := r.items(s, values, true); err == nil && len(items) == 1 {
			values[s.def.As] = items[0]
		}
	}
	r.deadlinePassed(s, st.Wait.Deadline.Time, values)
	return r.run.Status
}
