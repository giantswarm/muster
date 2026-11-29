package runs

import (
	"context"
	"fmt"
	"maps"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/giantswarm/muster/v5/internal/durable/triggers"
	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// runView exposes the checkpoints an operator can act on. The controller's
// outbox, effect digests and raw observation cache are internal details.
type runView struct {
	Name         string                     `json:"name"`
	UID          types.UID                  `json:"uid,omitempty"`
	Namespace    string                     `json:"namespace"`
	Procedure    string                     `json:"procedure"`
	Subject      string                     `json:"subject"`
	State        string                     `json:"state"`
	Mode         v1.ProcedureMode           `json:"mode,omitempty"`
	Revision     *v1.ProcedureRunRevision   `json:"revision,omitempty"`
	Visited      []string                   `json:"visited"`
	Admission    *v1.RunAdmission           `json:"admission,omitempty"`
	Wait         *v1.ProcedureRunWait       `json:"wait,omitempty"`
	Refusals     []v1.ProcedureRefusal      `json:"refusals,omitempty"`
	PendingCall  *v1.ProcedurePendingCall   `json:"pendingCall,omitempty"`
	Children     map[string][]string        `json:"children,omitempty"`
	Escalation   *v1.ProcedureRunEscalation `json:"escalation,omitempty"`
	Conditions   []metav1.Condition         `json:"conditions,omitempty"`
	HeldWrites   int                        `json:"heldWrites"`
	DryRun       *v1.ProcedureRunDryRun     `json:"dryRun,omitempty"`
	Ended        bool                       `json:"ended"`
	Outcome      string                     `json:"outcome,omitempty"`
	CancelReason string                     `json:"cancelReason,omitempty"`
}

func explainRun(r *v1.ProcedureRun) runView {
	st := &r.Status
	return runView{Name: r.Name, UID: r.UID, Namespace: r.Namespace, Procedure: r.Spec.Procedure, Subject: r.Spec.Subject,
		State: st.State, Mode: st.Mode, Revision: st.Revision, Visited: append([]string{}, st.Visited...), Admission: st.Admission,
		Wait: st.Wait, Refusals: st.Refusals, PendingCall: st.PendingCall, Children: st.Children, Escalation: st.Escalation, Conditions: st.Conditions,
		HeldWrites: st.HeldWrites, DryRun: st.DryRun, Ended: st.Ended, Outcome: st.Outcome, CancelReason: st.CancelReason}
}

func subjectFilter(value any) (map[string]bool, error) {
	if value == nil || value == "" {
		return nil, nil
	}
	items, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("subjects must be an array of subject names")
	}
	requested := make(map[string]bool, len(items))
	for _, item := range items {
		s, ok := item.(string)
		if !ok || s == "" {
			return nil, fmt.Errorf("subjects must contain non-empty strings")
		}
		requested[s] = true
	}
	return requested, nil
}

func (p *RunTools) listRuns(ctx context.Context, ns string, args map[string]any) (any, error) {
	procedure, err := stringArg(args, "procedure", false)
	if err != nil {
		return nil, err
	}
	workflow, err := stringArg(args, "workflow", false)
	if err != nil {
		return nil, err
	}
	if workflow != "" {
		if procedure != "" && procedure != workflow {
			return nil, fmt.Errorf("procedure and workflow filters disagree")
		}
		procedure = workflow
	}
	state, err := stringArg(args, "state", false)
	if err != nil {
		return nil, err
	}
	subject, err := stringArg(args, "subject", false)
	if err != nil {
		return nil, err
	}
	requested, err := subjectFilter(args["subjects"])
	if err != nil {
		return nil, err
	}
	var list v1.ProcedureRunList
	opts := []client.ListOption{client.InNamespace(ns)}
	if procedure != "" {
		opts = append(opts, client.MatchingFields{v1.ProcedureRunProcedureField: procedure})
	}
	if err := p.kube.List(ctx, &list, opts...); err != nil {
		return nil, err
	}
	slices.SortFunc(list.Items, func(a, b v1.ProcedureRun) int { return triggers.CompareRunAge(&a, &b) })
	missing := maps.Clone(requested)
	runs := []runView{}
	for i := range list.Items {
		run := &list.Items[i]
		if state != "" && run.Status.State != state ||
			subject != "" && run.Spec.Subject != subject ||
			requested != nil && !requested[run.Spec.Subject] {
			continue
		}
		runs = append(runs, explainRun(run))
		delete(missing, run.Spec.Subject)
	}
	if workflow != "" {
		// all() over an empty or partial list could release a dependent run
		// before its siblings have even been created.
		if len(missing) > 0 {
			return nil, fmt.Errorf("waiting for subjects: %v", slices.Sorted(maps.Keys(missing)))
		}
		items := make([]map[string]any, 0, len(runs))
		for _, r := range runs {
			items = append(items, map[string]any{"name": r.Name, "subject": r.Subject, "visited": r.Visited})
		}
		return map[string]any{"items": items, "count": len(items)}, nil
	}
	return map[string]any{"runs": runs, "count": len(runs)}, nil
}
