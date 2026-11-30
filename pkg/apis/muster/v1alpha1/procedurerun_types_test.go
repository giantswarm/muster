package v1alpha1

import (
	"testing"

	"github.com/stretchr/testify/require"
	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

func TestProcedureRunSignalsDeepCopy(t *testing.T) {
	r := ProcedureRun{Status: ProcedureRunStatus{Signals: &ext.JSON{Raw: []byte(`{"a":1}`)}}}
	next := r.DeepCopy()
	next.Status.Signals.Raw[5] = '2'
	require.Equal(t, `{"a":1}`, string(r.Status.Signals.Raw))
	require.Equal(t, `{"a":2}`, string(next.Status.Signals.Raw))
}

func TestAdmissionEvidenceDeepCopy(t *testing.T) {
	grant := QueueLease{
		Inputs:   &QueueInputs{Gates: map[string]string{"capacity": "before"}},
		Readings: []QueueGateReading{{Answer: &ext.JSON{Raw: []byte(`{"n":1}`)}}},
	}
	queue := Queue{Status: QueueStatus{Leases: []QueueLease{grant}}}
	copy := queue.DeepCopy()
	copy.Status.Leases[0].Inputs.Gates["capacity"] = "after"
	copy.Status.Leases[0].Readings[0].Answer.Raw[5] = '2'
	require.Equal(t, "before", grant.Inputs.Gates["capacity"])
	require.JSONEq(t, `{"n":1}`, string(grant.Readings[0].Answer.Raw))

	run := ProcedureRun{Status: ProcedureRunStatus{
		Admission: &RunAdmission{Inputs: grant.Inputs}, ChildNames: map[string]string{"key": "change-1"},
	}}
	next := run.DeepCopy()
	next.Status.Admission.Inputs.Gates["capacity"] = "after"
	next.Status.ChildNames["key"] = "change-2"
	require.Equal(t, "before", run.Status.Admission.Inputs.Gates["capacity"])
	require.Equal(t, "change-1", run.Status.ChildNames["key"])
}
