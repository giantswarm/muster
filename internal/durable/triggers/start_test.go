package triggers

import (
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

func TestCompareRunAge(t *testing.T) {
	second := metav1.NewTime(time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC))
	run := func(name string, created metav1.Time, started time.Time, ordinal int64) v1.ProcedureRun {
		r := v1.ProcedureRun{ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: created}, Spec: v1.ProcedureRunSpec{Ordinal: ordinal}}
		if !started.IsZero() {
			MarkStarted(&r, started)
		}
		return r
	}
	at := second.Time
	runs := []v1.ProcedureRun{
		run("z-later-second", metav1.NewTime(at.Add(time.Second)), at, 1),
		run("a-started-last", second, at.Add(time.Millisecond), 1),
		run("m-started-first", second, at, 1),
		run("work-10", second, time.Time{}, 10),
		run("work-9", second, time.Time{}, 9),
		run("other-writer-b", second, time.Time{}, 0),
		run("other-writer-a", second, time.Time{}, 0),
	}
	slices.SortFunc(runs, func(a, b v1.ProcedureRun) int { return CompareRunAge(&a, &b) })
	var names []string
	for _, r := range runs {
		names = append(names, r.Name)
	}
	require.Equal(t, []string{
		"other-writer-a", "other-writer-b", "work-9", "work-10",
		"m-started-first", "a-started-last", "z-later-second",
	}, names)
	require.Equal(t, "2026-11-23T09:00:00.001Z", runs[5].Annotations[StartedAtAnnotation])
}
