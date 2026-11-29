package triggers

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric/noop"
	extv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clocktest "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

type testFence struct{ err error }

func (f *testFence) Check() error { return f.err }

type fixture struct {
	reading   Reading
	err       error
	read      Source
	calls     int
	delivered []string
	args      []map[string]any
}

func (*fixture) Release(string, string) {}
func (f *fixture) Observe(_ context.Context, s Source) (Reading, error) {
	f.calls++
	f.read = s
	return f.reading, f.err
}
func (f *fixture) Notify(_ context.Context, ns, tool string, args map[string]any, key string) error {
	f.delivered = append(f.delivered, ns+"/"+tool+"/"+key)
	f.args = append(f.args, args)
	return f.err
}

type harness struct {
	t       *testing.T
	ctrl    *Controller
	trigger *v1.Trigger
	source  *fixture
	clk     *clocktest.FakeClock
	kube    client.Client
	fence   *testFence
}

func newHarness(t *testing.T, spec v1.TriggerSpec) *harness {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(s))
	tr := &v1.Trigger{ObjectMeta: metav1.ObjectMeta{Name: "inbox", Namespace: "org", UID: "uid", Generation: 1}, Spec: spec}
	k := fake.NewClientBuilder().WithScheme(s).WithIndex(&v1.ProcedureRun{}, v1.ProcedureRunProcedureField, func(o client.Object) []string { return []string{o.(*v1.ProcedureRun).Spec.Procedure} }).WithStatusSubresource(&v1.Trigger{}, &v1.ProcedureRun{}).WithObjects(tr).Build()
	f := &fixture{}
	h := &harness{t: t, trigger: tr, source: f, kube: k, fence: &testFence{}, clk: clocktest.NewFakeClock(time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC))}
	h.restart()
	return h
}
func (h *harness) restart() {
	c, err := New(h.kube, h.trigger.Namespace, h.fence, h.clk, h.source, noop.NewMeterProvider().Meter(""))
	require.NoError(h.t, err)
	h.ctrl = c
}
func (h *harness) step() v1.TriggerStatus {
	h.t.Helper()
	_, err := h.ctrl.Reconcile(h.t.Context(), client.ObjectKeyFromObject(h.trigger))
	require.NoError(h.t, err)
	require.NoError(h.t, h.kube.Get(h.t.Context(), client.ObjectKeyFromObject(h.trigger), h.trigger))
	return h.trigger.Status
}
func (h *harness) runs() []v1.ProcedureRun {
	h.t.Helper()
	var l v1.ProcedureRunList
	require.NoError(h.t, h.kube.List(h.t.Context(), &l))
	return l.Items
}

func listSpec() v1.TriggerSpec {
	return v1.TriggerSpec{
		Procedure: "item", Subject: "item.id", Queue: "start", Fields: map[string]string{"owner": "item.owner"},
		Source: v1.TriggerSource{Tool: "board.list", Items: "result.items.filter(i, i.ready)", Key: "item.id", Version: "item.version"},
	}
}
func board(version string) Reading {
	return Reading{Result: map[string]any{"items": []any{
		map[string]any{"id": "org/repo#1", "version": version, "owner": "team", "ready": true},
		map[string]any{"id": "other", "version": version, "ready": false},
	}}, Interval: time.Minute}
}

func TestOneRunPerSubjectAndVersion(t *testing.T) {
	h := newHarness(t, listSpec())
	for _, tc := range []struct {
		version string
		end     bool
		want    int
	}{
		{"A", false, 1}, {"A", false, 1}, {"B", false, 1}, {"A", true, 1},
		{"B", true, 2}, {"B", false, 2}, {"A", true, 3}, {"A", true, 3},
	} {
		if tc.end {
			runs := h.runs()
			r := runs[len(runs)-1]
			r.Status.Ended = true
			r.Status.Outcome = "not-ready"
			require.NoError(t, h.kube.Status().Update(t.Context(), &r))
		}
		h.source.reading = board(tc.version)
		st := h.step()
		require.Equal(t, map[string]string{"org/repo#1": tc.version}, st.Seen)
		require.Equal(t, observing, st.Condition.Type)
		l := h.runs()
		require.Len(t, l, tc.want)
		require.Equal(t, fmt.Sprintf("item-org-repo-1-%d", tc.want), l[len(l)-1].Name)
		require.JSONEq(t, `{"owner":"team"}`, string(l[0].Spec.Fields.Raw))
		require.Equal(t, "start", l[0].Spec.Queue)
		h.clk.Step(time.Minute)
	}
}

func TestCreatePrecedesCheckpointAndSurvivesHandover(t *testing.T) {
	h := newHarness(t, listSpec())
	h.source.reading = board("A")
	// Lose leadership just after Create and before the status write.
	h.ctrl.client = interceptor.NewClient(h.kube.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, o client.Object, opts ...client.CreateOption) error {
			err := c.Create(ctx, o, opts...)
			h.fence.err = errors.New("lost lease")
			return err
		}})
	_, err := h.ctrl.Reconcile(t.Context(), client.ObjectKeyFromObject(h.trigger))
	require.ErrorContains(t, err, "lost lease")
	before := h.runs()
	require.Len(t, before, 1)
	h.fence.err = nil
	h.restart()
	s := h.step()
	require.Equal(t, "A", s.Seen["org/repo#1"])
	h.trigger = &v1.Trigger{ObjectMeta: metav1.ObjectMeta{Name: "second", Namespace: "org"}, Spec: listSpec()}
	require.NoError(t, h.kube.Create(t.Context(), h.trigger))
	h.step()
	require.Equal(t, before, h.runs())
}

func TestConditionalCreateAndNameCollisions(t *testing.T) {
	h := newHarness(t, listSpec())
	spec := v1.ProcedureRunSpec{Procedure: "item", Subject: "ops#1", Version: "A"}
	start := make(chan struct{})
	errs := make(chan error, 16)
	var wg sync.WaitGroup
	for range cap(errs) {
		wg.Go(func() {
			<-start
			errs <- h.ctrl.startBatch(t.Context(), "org", spec.Procedure, []subject{{spec: spec}})
		})
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.Len(t, h.runs(), 1)
	for _, s := range []string{"ops/1", strings.Repeat("ops", 100)} {
		spec.Subject = s
		require.NoError(t, h.ctrl.startBatch(t.Context(), "org", spec.Procedure, []subject{{spec: spec}}))
		require.NoError(t, h.ctrl.startBatch(t.Context(), "org", spec.Procedure, []subject{{spec: spec}}))
	}
	l := h.runs()
	require.Len(t, l, 3)
	for _, r := range l {
		require.LessOrEqual(t, len(r.Name), 63)
	}
}

func TestScheduleInTimeZoneThroughRestart(t *testing.T) {
	spec := v1.TriggerSpec{Source: v1.TriggerSource{Schedule: &v1.TriggerSchedule{Cron: "0 9 * * *", TimeZone: "Europe/Berlin"}}, Subject: "string(item.due)", Procedure: "report"}
	h := newHarness(t, spec)
	first := h.clk.Now().Add(23 * time.Hour)
	require.Equal(t, first, h.step().NextPollAt.UTC())
	require.Empty(t, h.runs())
	h.clk.Step(23 * time.Hour)
	h.step()
	h.restart()
	h.step()
	one := h.runs()
	require.Len(t, one, 1)
	require.Equal(t, first.Format(time.RFC3339), one[0].Spec.Subject)
	h.clk.Step(25 * time.Hour)
	require.Equal(t, first.Add(48*time.Hour), h.step().NextPollAt.UTC())
	require.Len(t, h.runs(), 2)
	require.Zero(t, h.source.calls)
}

func TestFailureGapAndRecovery(t *testing.T) {
	spec := listSpec()
	spec.Fields = nil
	spec.Source.Args = &extv1.JSON{Raw: []byte(`{"since":"${ cursor }"}`)}
	spec.Source.Cursor, spec.Source.Gap = "result.cursor", "result.truncated"
	spec.OnGap = []v1.TriggerGapCall{{Call: "notify.post", Args: &extv1.JSON{Raw: []byte(`{"text":"missing after ${ gap.cursor }"}`)}}}
	h := newHarness(t, spec)
	answer := func(cursor string, gap bool) {
		h.source.reading = board("A")
		h.source.reading.Result["cursor"] = cursor
		h.source.reading.Result["truncated"] = gap
	}
	answer("c1", false)
	good := h.step()
	h.clk.Step(time.Minute)
	h.source.err = errors.New("board.list: offline")
	st := h.step()
	require.Equal(t, unobserved, st.Condition.Type)
	require.Equal(t, *good.LastAnswerAt, st.Condition.Since)
	h.clk.Step(time.Minute)
	require.Equal(t, st.Condition.Since, h.step().Condition.Since)
	h.clk.Step(time.Minute)
	h.source.err = nil
	answer("c5", true)
	st = h.step()
	require.Equal(t, map[string]any{"since": "c1"}, h.source.read.Arguments)
	require.Equal(t, gapCondition, st.Condition.Type)
	require.Equal(t, "c5", st.Cursor)
	require.Empty(t, h.source.delivered)
	h.restart()
	st = h.step()
	require.Nil(t, st.PendingGap)
	require.Equal(t, "missing after c1", h.source.args[0]["text"])
	h.clk.Step(time.Minute)
	answer("c6", true)
	require.Equal(t, st.Condition.Since, h.step().Condition.Since)
	h.clk.Step(time.Minute)
	answer("c7", false)
	require.Equal(t, observing, h.step().Condition.Type)
	require.Equal(t, []string{"org/notify.post/uid/gap/1/0"}, h.source.delivered)
	h.clk.Step(time.Minute)
	answer("c9", true)
	h.step()
	h.step()
	require.Equal(t, "org/notify.post/uid/gap/2/0", h.source.delivered[1])
	require.Len(t, h.runs(), 1)
}

func TestEventsDrainAndCheckpoint(t *testing.T) {
	h := newHarness(t, v1.TriggerSpec{Procedure: "invoice", Subject: "item.data.id", Source: v1.TriggerSource{Events: &v1.TriggerEvents{Server: "mail", Name: "received"}}})
	h.source.reading = Reading{Result: map[string]any{"cursor": "c1", "truncated": false, "events": []any{map[string]any{"eventId": "e1", "data": map[string]any{"id": "m1"}}}}, More: true}
	st := h.step()
	require.Equal(t, h.clk.Now(), st.NextPollAt.UTC())
	require.Equal(t, "received", h.source.read.Event)
	h.source.reading = Reading{Result: map[string]any{"cursor": nil, "truncated": false, "events": []any{}}}
	st = h.step()
	require.Equal(t, "c1", h.source.read.Cursor)
	require.Empty(t, st.Cursor)
	require.Len(t, h.runs(), 1)
}

func TestMalformedAnswersNeverAdvanceCursor(t *testing.T) {
	for _, mutate := range []func(map[string]any){
		func(v map[string]any) { v["items"] = false }, func(v map[string]any) { delete(v, "items") }, func(v map[string]any) { v["gap"] = "yes" },
		func(v map[string]any) { v["cursor"] = 12 }, func(v map[string]any) { v["items"] = []any{map[string]any{"ready": true}} }} {
		spec := listSpec()
		spec.Source.Cursor = "result.cursor"
		spec.Source.Gap = "result.gap"
		h := newHarness(t, spec)
		h.source.reading = board("A")
		r := h.source.reading.Result
		r["cursor"] = "c1"
		r["gap"] = false
		mutate(r)
		st := h.step()
		require.Equal(t, unobserved, st.Condition.Type)
		require.Empty(t, st.Cursor)
		require.Empty(t, h.runs())
	}
}

func TestSourceRefusedConditionAndDryRunModeTransition(t *testing.T) {
	h := newHarness(t, listSpec())
	mode := v1.ProcedureModeDryRun
	h.ctrl.SetProcedureMode(func(context.Context, string, string) v1.ProcedureMode { return mode })

	h.source.err = &SourceRefusedError{Reason: ReasonNotReadOnly, Message: "board.list: readOnlyHint is false"}
	st := h.step()
	require.NotNil(t, st.Condition)
	require.Equal(t, ConditionSourceRefused, st.Condition.Type)
	require.Contains(t, st.Condition.Reason, "readOnlyHint is false")
	require.True(t, h.source.read.RequireTrusted, "dryRun procedure requests trusted source read")
	require.Empty(t, h.runs())

	h.source.err = nil
	h.source.reading = board("v1")
	h.clk.Step(time.Minute)
	st = h.step()
	require.Equal(t, observing, st.Condition.Type)
	require.Len(t, h.runs(), 1)

	// Mark the first dry run ended dryRun; another poll in dryRun mode with the same version starts nothing.
	r := h.runs()[0]
	r.Status.Mode = v1.ProcedureModeDryRun
	r.Status.Ended = true
	r.Status.Outcome = "dryRun"
	require.NoError(t, h.kube.Status().Update(t.Context(), &r))
	h.clk.Step(time.Minute)
	h.step()
	require.Len(t, h.runs(), 1)

	// Switching the procedure to live starts one live run for the dry-ended subject without waiting for a version change.
	mode = v1.ProcedureModeLive
	h.clk.Step(time.Minute)
	h.step()
	require.False(t, h.source.read.RequireTrusted, "live procedure does not require trustedServers for source read")
	require.Len(t, h.runs(), 2)
	// Subsequent polls with the live run open or ended with a live outcome start nothing more.
	h.clk.Step(time.Minute)
	h.step()
	require.Len(t, h.runs(), 2)
}
