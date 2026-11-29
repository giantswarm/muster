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
