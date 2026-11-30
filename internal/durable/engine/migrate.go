package engine

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/giantswarm/muster/v5/internal/durable/history"
	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// OpenRun is a run that has not ended, as a migration check reads it.
type OpenRun struct {
	Name       string
	Generation int64
	State      string
}

// CheckMigration returns why rev can't be accepted with these open runs, or
// nil. A revision that maps an older generation must map every state an
// open run of that generation is in; it is refused as a whole otherwise, so
// no run moves and no run is stranded in a state the mapping forgot. Runs of
// generations the revision doesn't map stay on their revision.
func CheckMigration(rev *Revision, open []OpenRun) error {
	var missing []string
	for _, run := range open {
		mapping, ok := rev.Migration(run.Generation)
		if !ok || run.Generation == rev.Generation {
			continue
		}
		if _, mapped := mapping[run.State]; !mapped {
			missing = append(missing, fmt.Sprintf("run %s is in state %s of revision %d", run.Name, run.State, run.Generation))
		}
	}
	if len(missing) == 0 {
		return nil
	}
	slices.Sort(missing)
	return fmt.Errorf("%w: migrate doesn't map every occupied state: %s", ErrRefused, strings.Join(missing, "; "))
}

// Migrate moves a run pinned to old onto rev, when rev maps old's
// generation, and reports whether it moved. The run goes on in the state the
// mapping names. Where the new state begins with the same steps as the old
// one up to where the run is, it keeps its place, attempt and wait, so no
// call is made again; otherwise it starts the new state from its first step
// as a new attempt.
func Migrate(old, rev *Revision, run Run, now time.Time) (musterv1alpha1.ProcedureRunStatus, bool) {
	st := run.Status
	if st.Ended || st.Leaving != nil || st.PendingCall != nil || st.Revision == nil || st.Revision.Generation == rev.Generation {
		return st, false
	}
	mapping, ok := rev.Migration(st.Revision.Generation)
	if !ok {
		return st, false
	}
	to, ok := mapping[st.State]
	if !ok || !rev.HasState(to) {
		return st, false
	}
	r := &runner{rev: rev, run: copyRun(run), now: now}
	s := &r.run.Status
	from := s.State
	r.record(musterv1alpha1.ProcedureRunHistoryEntry{
		Kind: string(history.KindMigrated), State: to, Attempt: s.Attempts[from],
		Arguments: encodeJSON(map[string]any{
			"from": from, "to": to, "fromRevision": st.Revision.Generation, "toRevision": rev.Generation,
		}),
	})
	s.Revision = &musterv1alpha1.ProcedureRunRevision{Generation: rev.Generation, ProcedureUID: rev.ProcedureUID}
	keepsPlace := old != nil && samePrefix(old.states[from], rev.states[to], s.Step)
	keepsWait := keepsPlace && s.Wait != nil && samePrefix(old.states[from], rev.states[to], s.Step+1)
	if s.Attempts == nil {
		s.Attempts = map[string]int{}
	}
	if from != to {
		s.Previous, s.State = from, to
		s.Visited = append(s.Visited, to)
	}
	if keepsPlace {
		if from != to {
			s.Attempts[to] = s.Attempts[from]
		}
		if !samePrefix(old.states[from], rev.states[to], s.Step+1) {
			s.Iteration = nil
			s.Refusals = nil
		}
		if !keepsWait {
			s.Wait = nil
		}
	} else if len(s.Tasks) > 0 {
		// The old steps began tasks: cancel them before the state starts over.
		s.Step, s.Wait, s.Iteration, s.Refusals = 0, nil, nil, nil
		s.Leaving = &musterv1alpha1.ProcedureExit{To: to}
	} else {
		s.Attempts[to]++
		s.Step, s.Wait = 0, nil
		s.Iteration = nil
		s.Refusals = nil
		s.Effects = nil
		results := decodeResults(s.Results)
		for _, step := range rev.states[to].steps {
			delete(results, step.id)
			delete(s.HeldUnknowns, step.id)
		}
		if len(s.HeldUnknowns) == 0 {
			s.HeldUnknowns = nil
		}
		s.Results = encodeJSON(results)
	}
	if a := s.Admission; a != nil && !a.Admitted {
		// A request not granted yet is rendered again by the new revision.
		s.Admission = nil
	}
	r.settle()
	return *s, true
}

// samePrefix reports whether the first n steps of a and b are the same steps.
func samePrefix(a, b *state, n int) bool {
	if a == nil || b == nil || len(a.steps) < n || len(b.steps) < n {
		return false
	}
	for i := range n {
		x, y := a.steps[i], b.steps[i]
		if !reflect.DeepEqual(x.def, y.def) {
			return false
		}
	}
	return true
}
