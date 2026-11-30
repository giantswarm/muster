package runs

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clocktest "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/giantswarm/muster/v5/internal/durable/history"
	v1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// Exercise the create/checkpoint crash window against a real API server, then
// drive the recovered run to its outcome with the engine's Postgres history.
func TestTriggerHandoverWithPostgresEnvtest(t *testing.T) {
	dsn := os.Getenv("MUSTER_TEST_POSTGRES_DSN")
	if dsn == "" || os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("requires test-envtest's API server and Postgres")
	}
	ctx := t.Context()
	testEnv := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "..", "helm", "muster", "crds")}, ErrorIfCRDPathMissing: true}
	rest, err := testEnv.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, testEnv.Stop()) })
	kube, err := client.NewWithWatch(rest, client.Options{Scheme: testScheme()})
	require.NoError(t, err)
	// Each test owns its schema on the existing CI database.
	admin, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	schema := "trigger_" + uuid.New().String()
	ident := pgx.Identifier{schema}.Sanitize()
	_, err = admin.Exec(ctx, "CREATE SCHEMA "+ident)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, e := admin.Exec(context.Background(), "DROP SCHEMA "+ident+" CASCADE")
		require.NoError(t, e)
	})
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	q := u.Query()
	q.Set("search_path", ident)
	u.RawQuery = q.Encode()
	store, err := history.OpenPostgres(ctx, history.Options{DSN: u.String()})
	require.NoError(t, err)
	t.Cleanup(store.Close)
	clk := clocktest.NewFakeClock(t0)
	tools := newFakeTools(clk)
	tools.answer("fixture.check", text(`{"items":[{"id":"r1","version":"A"}]}`))
	principal := registerPrincipals(t)
	principal.p.Namespace = "default"
	principal.p.MusterNamespace = "default"
	// The Procedure leaves its mode out, so it runs dry, and a dry run's
	// Trigger reads only a server whose readOnlyHint muster trusts.
	config := Config{
		Client: kube, Namespace: "default", History: store, Revisions: HistoryRevisions{Store: store}, Tools: tools, Fence: &fence{}, Clock: clk,
		DryRunTrustedServers: []string{"fixture"},
	}
	c, err := New(config)
	require.NoError(t, err)
	proc := &v1.Procedure{ObjectMeta: metav1.ObjectMeta{Name: "item", Namespace: "default"}, Spec: v1.ProcedureSpec{
		Start: "CHECK", States: map[string]v1.ProcedureState{"CHECK": {Transitions: []v1.ProcedureTransition{{End: "not-ready"}}}},
	}}
	require.NoError(t, kube.Create(ctx, proc))
	require.NoError(t, c.ReconcileProcedure(ctx, client.ObjectKeyFromObject(proc)))
	trigger := &v1.Trigger{ObjectMeta: metav1.ObjectMeta{Name: "board", Namespace: "default"}, Spec: v1.TriggerSpec{
		Procedure: "item", Subject: "item.id", Source: v1.TriggerSource{Tool: "fixture.check", Items: "result.items", Key: "item.id", Version: "item.version"},
	}}
	require.NoError(t, kube.Create(ctx, trigger))
	config.Client = interceptor.NewClient(kube, interceptor.Funcs{SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
		return errors.New("checkpoint refused")
	}})
	first, err := New(config)
	require.NoError(t, err)
	_, err = first.triggers.Reconcile(ctx, client.ObjectKeyFromObject(trigger))
	require.ErrorContains(t, err, "checkpoint refused")
	pred := &v1.ProcedureRun{}
	runKey := client.ObjectKey{Name: "item-r1-1", Namespace: "default"}
	require.NoError(t, kube.Get(ctx, runKey, pred))
	uid := pred.UID
	require.NotEmpty(t, uid)
	// A fresh controller has no local record of the poll. It must find the existing run.
	config.Client = kube
	next, err := New(config)
	require.NoError(t, err)
	_, err = next.triggers.Reconcile(ctx, client.ObjectKeyFromObject(trigger))
	require.NoError(t, err)
	for range 3 {
		_, err = next.ReconcileRun(ctx, runKey)
		require.NoError(t, err)
	}
	require.NoError(t, kube.Get(ctx, runKey, pred))
	require.Equal(t, uid, pred.UID)
	require.Equal(t, "not-ready", pred.Status.Outcome)
	rows, err := store.List(ctx, string(uid))
	require.NoError(t, err)
	require.NotEmpty(t, rows)
	another := &v1.Trigger{ObjectMeta: metav1.ObjectMeta{Name: "board-two", Namespace: "default"}, Spec: trigger.Spec}
	require.NoError(t, kube.Create(ctx, another))
	_, err = next.triggers.Reconcile(ctx, client.ObjectKeyFromObject(another))
	require.NoError(t, err)
	clk.Step(time.Minute)
	tools.answer("fixture.check", text(`{"items":[{"id":"r1","version":"B"}]}`))
	_, err = next.triggers.Reconcile(ctx, client.ObjectKeyFromObject(trigger))
	require.NoError(t, err)
	var list v1.ProcedureRunList
	require.NoError(t, kube.List(ctx, &list, client.InNamespace("default")))
	require.Len(t, list.Items, 2)
	successor := &v1.ProcedureRun{}
	require.NoError(t, kube.Get(ctx, client.ObjectKey{Name: "item-r1-2", Namespace: "default"}, successor))
	require.Equal(t, "B", successor.Spec.Version)
}
