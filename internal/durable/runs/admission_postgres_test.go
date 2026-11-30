//go:build envtest

package runs

import (
	"context"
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
	"k8s.io/utils/ptr"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	"github.com/giantswarm/muster/v5/internal/durable/history"
	api "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

// Commit a batch, lose the leader before either run sees its decision, then
// let the replacement leader's real informers drive both runs. The second
// run must wake on release and each run must have exactly one admission row.
func TestQueueGrantHandoverWithPostgresEnvtest(t *testing.T) {
	dsn := os.Getenv("MUSTER_TEST_POSTGRES_DSN")
	if dsn == "" || os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("requires test-envtest's API server and Postgres")
	}
	ctx := t.Context()
	env := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "..", "helm", "muster", "crds")}, ErrorIfCRDPathMissing: true}
	rest, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })
	kube, err := client.New(rest, client.Options{Scheme: testScheme()})
	require.NoError(t, err)
	store := queueTestPostgres(t, dsn)
	clk := clocktest.NewFakeClock(t0)
	tools := newFakeTools(clk)
	const namespace = "default"
	cfg := Config{Client: kube, Namespace: namespace, Clock: clk, Tools: tools, Fence: &fence{}, History: store, Revisions: HistoryRevisions{Store: store}}
	first, err := New(cfg)
	require.NoError(t, err)
	proc := &api.Procedure{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "work"}}
	require.NoError(t, yaml.Unmarshal([]byte(queueProcedure), &proc.Spec))
	require.NoError(t, kube.Create(ctx, proc))
	require.NoError(t, first.ReconcileProcedure(ctx, client.ObjectKeyFromObject(proc)))
	queue := &api.Queue{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "starts"}, Spec: api.QueueSpec{Limits: []api.QueueLimit{{Name: "items per person", Key: "entry.fields.owner", Max: ptr.To(1)}}}}
	require.NoError(t, kube.Create(ctx, queue))
	newRun := func(name string) *api.ProcedureRun {
		run := &api.ProcedureRun{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}, Spec: api.ProcedureRunSpec{Procedure: proc.Name, Subject: name}}
		require.NoError(t, kube.Create(ctx, run))
		_, err := first.ReconcileRun(ctx, client.ObjectKeyFromObject(run))
		require.NoError(t, err)
		return run
	}
	a, b := newRun("a"), newRun("b")
	require.NoError(t, first.reconcileQueue(ctx, client.ObjectKeyFromObject(queue)))
	require.Zero(t, tools.total())
	next, err := New(cfg)
	require.NoError(t, err)
	watch, err := ctrlcache.New(rest, ctrlcache.Options{Scheme: kube.Scheme(), DefaultNamespaces: map[string]ctrlcache.Config{namespace: {}}})
	require.NoError(t, err)
	term, cancel := context.WithCancel(ctx)
	cacheDone, workerDone := make(chan error, 1), make(chan error, 1)
	go func() { cacheDone <- watch.Start(term) }()
	go func() { workerDone <- next.Run(term, watch) }()
	defer func() { cancel(); require.NoError(t, <-workerDone); require.NoError(t, <-cacheDone) }()
	require.Eventually(t, func() bool {
		if kube.Get(ctx, client.ObjectKeyFromObject(b), b) != nil || b.Status.Admission == nil {
			return false
		}
		return b.Status.Admission.Hold != nil && b.Status.Admission.Hold.Reason == "limit items per person owner=alice 1/1" && tools.count("fixture.check") == 1
	}, 30*time.Second, 50*time.Millisecond)
	require.Equal(t, 1, tools.count("fixture.mark"))
	tools.answer("fixture.check", text(`{"status":"done"}`))
	// Wait until the first poll has scheduled its next read before advancing.
	require.Eventually(t, clk.HasWaiters, 5*time.Second, 10*time.Millisecond)
	clk.Step(time.Minute)
	require.Eventually(t, func() bool {
		if kube.Get(ctx, client.ObjectKeyFromObject(queue), queue) != nil || queue.Status.Leased != 0 {
			return false
		}
		for _, r := range []*api.ProcedureRun{a, b} {
			if kube.Get(ctx, client.ObjectKeyFromObject(r), r) != nil || !r.Status.Ended {
				return false
			}
			rows, err := store.List(ctx, string(r.UID))
			if err != nil {
				return false
			}
			n := 0
			for _, row := range rows {
				if row.Kind == history.KindDecided && row.Step == "admission" && row.Outcome == "admitted" {
					n++
				}
			}
			if n != 1 {
				return false
			}
		}
		return true
	}, 30*time.Second, 50*time.Millisecond)
	require.Equal(t, 2, tools.count("fixture.mark"))
}

func queueTestPostgres(t *testing.T, dsn string) *history.Postgres {
	t.Helper()
	ctx := t.Context()
	admin, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	schema := pgx.Identifier{"queue_" + uuid.NewString()}.Sanitize()
	_, err = admin.Exec(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		require.NoError(t, err)
	})
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	store, err := history.OpenPostgres(ctx, history.Options{DSN: u.String()})
	require.NoError(t, err)
	t.Cleanup(store.Close)
	return store
}
