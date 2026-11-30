package triggers

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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

func TestChildNameAndCreateReplay(t *testing.T) {
	h := newHarness(t, listSpec())
	parent := &v1.ProcedureRun{ObjectMeta: metav1.ObjectMeta{Name: "item", Namespace: "org", UID: "parent-1"}}
	start := func(subject, key string) *v1.ProcedureRun {
		t.Helper()
		r, err := StartChild(t.Context(), h.kube, parent, v1.ProcedureRunSpec{Procedure: "change", Subject: subject}, key, h.clk.Now(), h.fence.Check)
		require.NoError(t, err)
		require.True(t, metav1.IsControlledBy(r, parent))
		return r
	}
	const subject = "fixture/P2/x"
	a := start(subject, "step-a")
	require.Equal(t, "change-fixture-p2-x-1", a.Name)
	require.EqualValues(t, 1, a.Spec.Ordinal)
	b := start(subject, "step-b")
	require.Equal(t, "change-fixture-p2-x-2", b.Name)
	require.Equal(t, a.Name, start(subject, "step-a").Name, "recover the create before the parent checkpoint")
	parent.UID = "parent-2"
	c := start(subject, "step-a")
	require.Equal(t, "change-fixture-p2-x-3", c.Name)
	require.Equal(t, c.Name, start(subject, "step-a").Name)
	parent.Name = strings.Repeat("a", 70)
	longSubject := "https://github.com/org-a/items/issues/101/org-a/service-a"
	long := start(longSubject, "step-c")
	require.LessOrEqual(t, len(long.Name), 63)
	require.Contains(t, long.Name, "change-https-github-")
	require.Len(t, long.Labels[ParentLabel], 63)
	require.Equal(t, long.Name, start(longSubject, "step-c").Name)
	other := start("fixture-p2-x", "step-d")
	require.NotEqual(t, a.Name, other.Name, "different subjects that normalize alike")
	require.Len(t, h.runs(), 5)
}

func TestChildCreatedBeforeUpgrade(t *testing.T) {
	h := newHarness(t, listSpec())
	parent := &v1.ProcedureRun{ObjectMeta: metav1.ObjectMeta{Name: "item", Namespace: "org", UID: "parent"}}
	legacy := &v1.ProcedureRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: "org", Name: "prun-key", OwnerReferences: []metav1.OwnerReference{
			*metav1.NewControllerRef(parent, v1.GroupVersion.WithKind(v1.KindProcedureRun)),
		}},
		Spec: v1.ProcedureRunSpec{Procedure: "change", Subject: "one"},
	}
	require.NoError(t, h.kube.Create(t.Context(), legacy))
	got, err := StartChild(t.Context(), h.kube, parent, legacy.Spec, "key", h.clk.Now(), h.fence.Check)
	require.NoError(t, err)
	require.Equal(t, legacy.Name, got.Name)
	require.Len(t, h.runs(), 1)
}

func TestChildOrdinalClaimedBetweenListAndCreate(t *testing.T) {
	h := newHarness(t, listSpec())
	parent := &v1.ProcedureRun{ObjectMeta: metav1.ObjectMeta{Name: "item", Namespace: "org", UID: "parent"}}
	spec := v1.ProcedureRunSpec{Procedure: "change", Subject: "one"}
	// Another step creates its child after this step lists the Procedure's runs.
	compete := func() error {
		_, err := StartChild(t.Context(), h.kube, parent, spec, "first", h.clk.Now(), h.fence.Check)
		return err
	}
	_, err := StartChild(t.Context(), h.kube, parent, spec, "second", h.clk.Now(), compete)
	require.True(t, apierrors.IsAlreadyExists(err))
	second, err := StartChild(t.Context(), h.kube, parent, spec, "second", h.clk.Now(), h.fence.Check)
	require.NoError(t, err)
	require.Equal(t, "change-one-2", second.Name)
	require.Len(t, h.runs(), 2)
}
