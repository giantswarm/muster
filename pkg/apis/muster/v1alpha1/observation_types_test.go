package v1alpha1

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func TestObservationSchemeAndWaitCheckpoint(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, AddToScheme(scheme))
	for _, kind := range []string{"Observation", "ObservationList"} {
		obj, err := scheme.New(GroupVersion.WithKind(kind))
		require.NoError(t, err)
		require.IsType(t, obj, obj.DeepCopyObject())
	}
	at := metav1.NewTime(time.Unix(100, 0))
	o := Observation{Spec: ObservationSpec{Arguments: &ext.JSON{Raw: []byte("{}")}}, Status: ObservationStatus{Readers: 2, LastAnswerAt: &at, Condition: &TriggerCondition{Type: "Observing", Since: at}}}
	copy := o.DeepCopy()
	copy.Status.Condition.Type = "Unobserved"
	copy.Spec.Arguments.Raw[0] = '['
	require.Equal(t, "Observing", o.Status.Condition.Type)
	require.Equal(t, "{}", string(o.Spec.Arguments.Raw))
	w := ProcedureRunWait{Readings: map[string]map[string]ProcedureWaitReading{"eligible": {"issue": {LastAnswerAt: &at}, "members": {}}}}
	saved := w.DeepCopy()
	saved.Readings["eligible"]["issue"].LastAnswerAt.Time = time.Unix(120, 0)
	require.Equal(t, int64(100), w.Readings["eligible"]["issue"].LastAnswerAt.Unix())
	require.Nil(t, saved.Readings["eligible"]["members"].LastAnswerAt)
}
