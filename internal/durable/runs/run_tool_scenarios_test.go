package runs

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	authv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/giantswarm/muster/v5/internal/api"
	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// apiServerSecond is the creation timestamp the API server stamps: whole
// seconds of its own clock, which muster's clock does not move. Runs a
// scenario starts in quick succession share one.
var apiServerSecond = metav1.NewTime(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))

// Supply the UID and creation time that a Kubernetes API server assigns.
func runToolProvider(h *harness, allowed bool) *RunTools {
	kube := interceptor.NewClient(h.client, interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		obj.SetUID(types.UID("uid-" + obj.GetName()))
		obj.SetCreationTimestamp(apiServerSecond)
		return c.Create(ctx, obj, opts...)
	}})
	caller := interceptor.NewClient(h.client, interceptor.Funcs{Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
		obj.(*authv1.SelfSubjectAccessReview).Status.Allowed = allowed
		return nil
	}})
	return NewRunTools(kube, ns, func(context.Context) (client.Client, string) { return caller, "" }, h.clock)
}

type runScenario struct {
	*harness
	provider *RunTools
}

func scenario(t *testing.T, procedure, queue string) *runScenario {
	h := newHarness(t)
	s := &runScenario{harness: h, provider: runToolProvider(h, true)}
	s.definition(procedure, 1)
	q := v1.Queue{ObjectMeta: metav1.ObjectMeta{Name: queue, Namespace: ns, Generation: 1},
		Spec: v1.QueueSpec{Limits: []v1.QueueLimit{{Name: "runs per team", Key: "entry.fields.team", Max: ptr.To(1)}}}}
	require.NoError(t, h.client.Create(h.ctx, &q))
	return s
}

func (s *runScenario) definition(name string, generation int64) {
	s.t.Helper()
	src, err := os.ReadFile("testdata/run-tools/" + name + ".yaml")
	require.NoError(s.t, err)
	s.applyProcedure(name, generation, string(src))
}

func (s *runScenario) call(tool string, args map[string]any) map[string]any {
	s.t.Helper()
	result, err := s.provider.ExecuteTool(s.ctx, tool, args)
	require.NoError(s.t, err)
	data, ok := asObject(result.StructuredContent)
	require.True(s.t, ok)
	return data
}

func (s *runScenario) start(procedure, subject string) string {
	s.t.Helper()
	result := s.call(api.ProcedureRunStart, map[string]any{"procedure": procedure, "subject": subject, "args": map[string]any{"owner": "first"}})
	require.Equal(s.t, true, result["created"])
	return result["run"].(string)
}

func (s *runScenario) admit(queue, run string) {
	s.t.Helper()
	s.reconcile(run)
	require.NoError(s.t, s.c.reconcileQueue(s.ctx, key(queue)))
	s.reconcile(run)
}

func TestRunToolsStartCancelSignal(t *testing.T) {
	s := scenario(t, "signalled", "one")
	s.serve("fixture.unmark", false, text(`{"unmarked":true}`))
	a := s.start("signalled", "board/a")
	again := s.call(api.ProcedureRunStart, map[string]any{"procedure": "signalled", "subject": "board/a", "args": map[string]any{"owner": "second"}})
	require.Equal(t, map[string]any{"run": a, "uid": "uid-" + a, "created": false}, again)
	require.JSONEq(t, `{"owner":"first"}`, string(s.get(a).Spec.Args.Raw))
	s.admit("one", a)
	require.Equal(t, "approval", s.get(a).Status.Wait.On)
	b := s.start("signalled", "board/b")
	s.admit("one", b)
	require.Equal(t, "limit runs per team team=org-a 1/1", s.get(b).Status.Admission.Hold.Reason)
	signal := func(value string) {
		before := s.get(a)
		s.call(api.ProcedureRunSignal, map[string]any{"run": a, "name": "approval", "value": value})
		s.c.runEvent(before, s.get(a))
		require.Contains(t, s.drain(), a)
	}
	signal("wait")
	require.Equal(t, "WAITING", s.get(a).Status.State)
	s.restart()
	signal("go")
	require.Equal(t, "WORKING", s.get(a).Status.State)
	require.Equal(t, "go", s.tools.requests("fixture.mark")[0].args["note"])
	rows, err := s.memory.List(s.ctx, "uid-"+a)
	require.NoError(t, err)
	var values []string
	for _, row := range rows {
		if row.Kind == "signalled" {
			var data map[string]string
			require.NoError(t, json.Unmarshal(row.Arguments, &data))
			require.Equal(t, "approval", data["name"])
			values = append(values, data["value"])
		}
	}
	require.Equal(t, []string{"wait", "go"}, values)
	s.call(api.ProcedureRunCancel, map[string]any{"run": a, "reason": "withdrawn"})
	s.reconcile(a)
	require.Equal(t, "cancelled", s.get(a).Status.Outcome)
	require.Equal(t, "withdrawn", s.tools.requests("fixture.unmark")[0].args["reason"])
	s.admit("one", b)
	require.Equal(t, "WAITING", s.get(b).Status.State)
	_, err = s.provider.ExecuteTool(s.ctx, api.ProcedureRunSignal, map[string]any{"run": a, "name": "approval", "value": "go"})
	require.ErrorContains(t, err, "ended")
	require.NotEqual(t, a, s.start("signalled", "board/a"))
}

func TestRunToolsGetAndListExplain(t *testing.T) {
	s := scenario(t, "explained", "reviews")
	s.serve("fixture.pr", true, text(`{"ci":"green","approved":false}`))
	// The subjects sort against the start order, so a list by name or
	// subject fails, as does one by the shared creation second.
	a := s.start("explained", "board/3")
	s.admit("reviews", a)
	s.clock.Step(10 * time.Minute)
	b := s.start("explained", "board/2")
	s.admit("reviews", b)
	s.definition("explained", 2)
	s.clock.Step(time.Minute)
	c := s.start("explained", "board/1")
	s.admit("reviews", c)
	s.definition("other", 1)
	other := s.start("other", "board/a")
	s.reconcile(other)
	get := func(name string) map[string]any { return s.call(api.ProcedureRunGet, map[string]any{"run": name}) }
	view := get(a)
	require.Equal(t, "REVIEW", view["state"])
	require.Equal(t, "live", view["mode"])
	wait := view["wait"].(map[string]any)
	require.Equal(t, "review", wait["on"])
	require.Equal(t, "person", wait["party"])
	require.Equal(t, t0.Format(time.RFC3339), wait["since"])
	require.Equal(t, t0.Add(48*time.Hour).Format(time.RFC3339), wait["deadline"])
	require.Equal(t, []any{"approved"}, wait["unmet"])
	require.Equal(t, true, view["admission"].(map[string]any)["admitted"])
	held := get(b)
	require.Equal(t, float64(1), held["revision"].(map[string]any)["generation"])
	hold := held["admission"].(map[string]any)["hold"].(map[string]any)
	require.Equal(t, "limit runs per team team=org-a 1/1", hold["reason"])
	require.Equal(t, t0.Add(10*time.Minute).Format(time.RFC3339), hold["since"])
	require.Equal(t, float64(2), get(c)["revision"].(map[string]any)["generation"])
	names := func(args map[string]any) []any {
		list := s.call(api.ProcedureRunList, args)
		var out []any
		for _, r := range list["runs"].([]any) {
			out = append(out, r.(map[string]any)["name"])
		}
		require.Equal(t, float64(len(out)), list["count"])
		return out
	}
	require.Equal(t, []any{a, b, c}, names(map[string]any{"procedure": "explained"}))
	require.Equal(t, []any{b, c}, names(map[string]any{"procedure": "explained", "state": "QUEUED"}))
	require.Equal(t, []any{a}, names(map[string]any{"procedure": "explained", "state": "REVIEW"}))
	require.Equal(t, []any{other}, names(map[string]any{"procedure": "other"}))
	require.Len(t, names(map[string]any{}), 4)
	deps := s.call(api.ProcedureRunList, map[string]any{"workflow": "explained", "subjects": []any{"board/3"}})
	require.Equal(t, []any{map[string]any{"name": a, "subject": "board/3", "visited": []any{"QUEUED", "REVIEW"}}}, deps["items"])
	require.Equal(t, float64(3), s.call(api.ProcedureRunList, map[string]any{"workflow": "explained", "subjects": ""})["count"])
}

func TestRunToolCancelCleansTasksThenChildrenThenOnCancel(t *testing.T) {
	h := newHarness(t)
	h.applyProcedure("parent", 1, `
mode: live
start: WORK
onCancel:
  - call: fixture.notify
states:
  WORK:
    steps:
      - {id: task, start: fixture.start, follow: fixture.check, cancel: fixture.stop}
      - {id: child, run: other, subject: '${ subject }'}
      - {id: wait, waitUntil: 'false', deadline: 1h, atDeadline: pass}
    transitions: [{end: done}]
`)
	s := &runScenario{harness: h, provider: runToolProvider(h, true)}
	s.definition("other", 1)
	h.serve("fixture.stop", false, text(`{}`))
	name := s.start("parent", "board/a")
	h.reconcile(name)
	view := s.call(api.ProcedureRunGet, map[string]any{"run": name})
	children := view["children"].(map[string]any)["child"].([]any)
	require.Len(t, children, 1)
	child := children[0].(string)
	h.tools.onCall = func(ref string) {
		switch ref {
		case "fixture.stop":
			require.Empty(t, h.get(child).Annotations[CancelAnnotation])
		case "fixture.notify":
			require.Equal(t, 1, h.tools.count("fixture.stop"))
			require.Equal(t, "withdrawn", h.get(child).Annotations[CancelAnnotation])
		}
	}
	s.call(api.ProcedureRunCancel, map[string]any{"run": name, "reason": "withdrawn"})
	h.reconcile(name)
	require.Equal(t, "cancelled", h.get(name).Status.Outcome)
	require.Equal(t, 1, h.tools.count("fixture.notify"))
}

func TestRunToolCancelBeforeFirstCheckpoint(t *testing.T) {
	h := newHarness(t)
	h.applyProcedure("quick", 1, `
mode: live
start: OPEN
onCancel: [{call: fixture.notify}]
states: {OPEN: {transitions: [{end: done}]}}
`)
	s := &runScenario{harness: h, provider: runToolProvider(h, true)}
	name := s.start("quick", "item")
	s.call(api.ProcedureRunCancel, map[string]any{"run": name, "reason": "withdrawn"})
	h.reconcile(name)
	require.Equal(t, "cancelled", h.get(name).Status.Outcome)
	require.Equal(t, 1, h.tools.count("fixture.notify"))
}
