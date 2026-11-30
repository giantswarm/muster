package engine

import (
	"slices"
	"time"

	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// readSlot names, in status.refusals, a read the run makes for itself: the
// follow of a task it started or the answer to a question it asked.
func (a Action) readSlot() string {
	if a.task != "" {
		return "follow/" + a.task
	}
	return "answer/" + a.Step
}

// RefuseRead records that the follow of a task or the answer to a question
// was refused, with the reason. Like a refused call, the read is not made
// again until its arguments change.
func RefuseRead(rev *Revision, run Run, a Action, reason string, now time.Time) v1.ProcedureRunStatus {
	r := runner{rev: rev, run: copyRun(run), now: now}
	st := &r.run.Status
	slot := a.readSlot()
	st.Refusals = slices.DeleteFunc(st.Refusals, func(f v1.ProcedureRefusal) bool { return f.Slot == slot })
	st.Refusals = append(st.Refusals, v1.ProcedureRefusal{Step: a.Step, Slot: slot, Digest: digest(a.Args), Reason: reason, Since: r.at()})
	return r.run.Status
}

// readRefused reports whether the read was refused with these arguments.
func readRefused(st *v1.ProcedureRunStatus, a Action) bool {
	slot, d := a.readSlot(), digest(a.Args)
	return slices.ContainsFunc(st.Refusals, func(f v1.ProcedureRefusal) bool { return f.Slot == slot && f.Digest == d })
}

// readAnswered drops the refusal of a read that answered.
func readAnswered(st *v1.ProcedureRunStatus, a Action) {
	slot := a.readSlot()
	st.Refusals = slices.DeleteFunc(st.Refusals, func(f v1.ProcedureRefusal) bool { return f.Slot == slot })
}

// FollowRefused reports whether the run recorded the follow of its task as
// refused. Such a follow is not read again, so a wait that depends on it
// can't be observed.
func FollowRefused(run Run, task string) bool {
	slot := Action{task: task}.readSlot()
	return slices.ContainsFunc(run.Status.Refusals, func(f v1.ProcedureRefusal) bool { return f.Slot == slot })
}
