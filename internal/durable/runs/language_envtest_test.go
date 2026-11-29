package runs

import (
	"os"
	"path/filepath"
	"testing"

	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	"github.com/giantswarm/muster/v5/internal/durable/history"
	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// Exercise CRD pruning, CEL diagnostics, revision selection and the history
// outbox together. A refused edit must never replace the runnable revision.
func TestDefinitionLanguageEnvtest(t *testing.T) {
	dsn := os.Getenv("MUSTER_TEST_POSTGRES_DSN")
	if os.Getenv("KUBEBUILDER_ASSETS") == "" || dsn == "" {
		t.Skip("requires envtest binaries and a disposable PostgreSQL database")
	}
	e := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "..", "helm", "muster", "crds")}, ErrorIfCRDPathMissing: true}
	cfg, err := e.Start()
	t.Cleanup(func() { require.NoError(t, e.Stop()) })
	require.NoError(t, err)
	k, err := client.New(cfg, client.Options{Scheme: testScheme()})
	require.NoError(t, err)
	db, err := history.OpenPostgres(t.Context(), history.Options{DSN: dsn})
	require.NoError(t, err)
	t.Cleanup(db.Close)
	h := newHarness(t)
	config := Config{Client: k, Namespace: "default", History: db, Revisions: HistoryRevisions{Store: db}, Tools: h.tools, Fence: &fence{}, Clock: h.clock}
	c, err := New(config)
	require.NoError(t, err)
	p := &v1.Procedure{ObjectMeta: metav1.ObjectMeta{Name: "checked", Namespace: "default"}}
	require.NoError(t, yaml.Unmarshal([]byte(`
mode: live
start: CHECK
let: {keep: true}
states:
  CHECK:
    steps: [{id: check, if: keep, call: fixture.check}]
    transitions: [{when: "check.status == 'running'", end: done}]
`), &p.Spec))
	require.NoError(t, k.Create(t.Context(), p))
	key := client.ObjectKeyFromObject(p)
	require.NoError(t, c.ReconcileProcedure(t.Context(), key))
	require.NoError(t, k.Get(t.Context(), key, p))
	require.Equal(t, int64(1), p.Status.CurrentRevision)
	accepted := p.Spec.DeepCopy()
	for _, tc := range []struct {
		expr          string
		field, reason string
	}{
		{"chek.status == 'done'", "when", "UndeclaredReference"},
		{"subjet", "args.subject", "UndeclaredReference"},
		{"size(subject) > '2'", "if", "TypeError"},
	} {
		p.Spec = *accepted.DeepCopy()
		state := p.Spec.States["CHECK"]
		switch tc.field {
		case "when":
			state.Transitions[0].When = tc.expr
		case "args.subject":
			state.Steps[0].Args = &ext.JSON{Raw: []byte(`{"subject":"${ subjet }"}`)}
		default:
			state.Steps[0].If = tc.expr
		}
		p.Spec.States["CHECK"] = state
		require.NoError(t, k.Update(t.Context(), p))
		require.NoError(t, c.ReconcileProcedure(t.Context(), key))
		require.NoError(t, k.Get(t.Context(), key, p))
		require.Equal(t, int64(1), p.Status.CurrentRevision)
		refused := condition(p.Status.Conditions, ConditionDefinitionRefused)
		require.NotNil(t, refused)
		require.Equal(t, tc.reason, refused.Reason)
		require.Contains(t, refused.Message, tc.expr)
		require.Contains(t, refused.Message, tc.field)
		require.Contains(t, refused.Message, "column")
		require.Equal(t, p.Generation, refused.ObservedGeneration)
	}
	c, err = New(config)
	require.NoError(t, err)
	run := &v1.ProcedureRun{ObjectMeta: metav1.ObjectMeta{Name: "example", Namespace: "default"}, Spec: v1.ProcedureRunSpec{Procedure: "checked", Subject: "example"}}
	require.NoError(t, k.Create(t.Context(), run))
	_, err = c.ReconcileRun(t.Context(), client.ObjectKeyFromObject(run))
	require.NoError(t, err)
	require.NoError(t, k.Get(t.Context(), client.ObjectKeyFromObject(run), run))
	require.Equal(t, "done", run.Status.Outcome)
	require.Equal(t, int64(1), run.Status.Revision.Generation)
	rows, err := db.List(t.Context(), string(run.UID))
	require.NoError(t, err)
	require.Len(t, rows, 3)
	require.Equal(t, history.KindCalled, rows[1].Kind)
	require.Equal(t, "1", rows[1].Revision)

	t.Run("verify and fix until exhaustion", func(t *testing.T) {
		spec, err := os.ReadFile(filepath.Join("testdata", "language", "fix-loop.yaml"))
		require.NoError(t, err)
		proc := &v1.Procedure{ObjectMeta: metav1.ObjectMeta{Name: "fix-loop", Namespace: "default"}}
		require.NoError(t, yaml.Unmarshal(spec, &proc.Spec))
		require.NoError(t, k.Create(t.Context(), proc))
		require.NoError(t, c.ReconcileProcedure(t.Context(), client.ObjectKeyFromObject(proc)))
		h.serve("fixture.verify", true, text(`{"green":false}`))
		h.serve("fixture.fix", false, text(`{}`))
		h.serve("klaus.create_decision", false, text(`{"decision":"question-1"}`))
		h.serve("klaus.decision", true, text(`{"state":"open"}`))
		run := &v1.ProcedureRun{ObjectMeta: metav1.ObjectMeta{Name: "loop", Namespace: "default"}, Spec: v1.ProcedureRunSpec{Procedure: proc.Name, Subject: "fixture/change"}}
		require.NoError(t, k.Create(t.Context(), run))
		key := client.ObjectKeyFromObject(run)
		_, err = c.ReconcileRun(t.Context(), key)
		require.NoError(t, err)
		require.NoError(t, k.Get(t.Context(), key, run))
		require.Equal(t, "ESCALATED", run.Status.State)
		require.Equal(t, 2, run.Status.Attempts["FIXING"])
		require.NotNil(t, run.Status.Wait)
		require.Equal(t, "question-1", run.Status.Wait.Ref)
		require.Contains(t, run.Status.Escalation.Reason, "2/2")
		rows, err := db.List(t.Context(), string(run.UID))
		require.NoError(t, err)
		var fixKeys []string
		for _, row := range rows {
			if row.Kind == history.KindCalled && row.Tool == "fixture.fix" {
				fixKeys = append(fixKeys, row.IdempotencyKey)
			}
		}
		require.Len(t, fixKeys, 2)
		require.NotEqual(t, fixKeys[0], fixKeys[1])
	})
}
