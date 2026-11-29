package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	coordinationv1 "k8s.io/client-go/kubernetes/typed/coordination/v1"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/giantswarm/muster/v5/internal/config"
	"github.com/giantswarm/muster/v5/internal/durable/history"
	"github.com/giantswarm/muster/v5/internal/durable/leader"
	musterv1alpha1 "github.com/giantswarm/muster/v5/pkg/apis/muster/v1alpha1"
)

const (
	testNamespace = "muster-system"
	testIdentity  = "muster-0"
)

func TestReplicaIdentity(t *testing.T) {
	env := func(vars map[string]string) func(string) string {
		return func(name string) string { return vars[name] }
	}
	host := func(name string, err error) func() (string, error) {
		return func() (string, error) { return name, err }
	}

	cases := []struct {
		name     string
		env      map[string]string
		hostname func() (string, error)
		want     string
	}{
		{name: "the pod's name wins", env: map[string]string{envPodName: "muster-7d9f-abcde", envReplicaID: "r1"}, hostname: host("node", nil), want: "muster-7d9f-abcde"},
		{name: "then the replica id", env: map[string]string{envReplicaID: "replica-1"}, hostname: host("node", nil), want: "replica-1"},
		{name: "then hostname and pid", env: nil, hostname: host("laptop", nil), want: "laptop-4242"},
		{name: "a hostname that fails", env: nil, hostname: host("", errors.New("no hostname")), want: "muster-4242"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, replicaIdentity(env(tc.env), tc.hostname, 4242))
		})
	}
}

func TestLeaderTimings(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		t.Setenv(envLeaseDuration, "")
		t.Setenv(envRenewDeadline, "")
		t.Setenv(envRetryPeriod, "")
		lease, renew, retry := leaderTimings()
		assert.Equal(t, leader.DefaultLeaseDuration, lease)
		assert.Equal(t, leader.DefaultRenewDeadline, renew)
		assert.Equal(t, leader.DefaultRetryPeriod, retry)
	})
	t.Run("from the environment", func(t *testing.T) {
		t.Setenv(envLeaseDuration, "4s")
		t.Setenv(envRenewDeadline, "2s")
		t.Setenv(envRetryPeriod, "500ms")
		lease, renew, retry := leaderTimings()
		assert.Equal(t, 4*time.Second, lease)
		assert.Equal(t, 2*time.Second, renew)
		assert.Equal(t, 500*time.Millisecond, retry)
	})
}

func TestNewElectorRefusesTimingsThatDoNotFit(t *testing.T) {
	_, err := newElector(fake.NewClientset().CoordinationV1(), testNamespace, testIdentity, 3*time.Second, 2*time.Second, time.Second)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must be less than the lease duration")
}

func TestValidateDSNs(t *testing.T) {
	require.NoError(t, validateDSNs(config.PostgresConfig{}))
	require.NoError(t, validateDSNs(config.PostgresConfig{DSN: "postgres://muster@db:5432/muster", MigrateDSN: "postgres://owner@db/muster"}))

	err := validateDSNs(config.PostgresConfig{DSN: "postgres://muster:secret@db:notaport/muster"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "procedures.postgres.dsn")
	assert.NotContains(t, err.Error(), "secret", "the password stays out of the error")

	err = validateDSNs(config.PostgresConfig{DSN: "postgres://muster@db/muster", MigrateDSN: "postgres://%zz"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "procedures.postgres.migrateDsn")
}

// fakePostgres is a postgresStore over memory that records its Close.
type fakePostgres struct {
	*history.Memory
	closed chan struct{}
}

func (f fakePostgres) Close() { close(f.closed) }

// recordedWaits records the pauses asked for and returns at once.
type recordedWaits struct {
	mu    sync.Mutex
	waits []time.Duration
}

func (r *recordedWaits) wait(ctx context.Context, d time.Duration) error {
	r.mu.Lock()
	r.waits = append(r.waits, d)
	r.mu.Unlock()
	return ctx.Err()
}

func (r *recordedWaits) all() []time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]time.Duration(nil), r.waits...)
}

func TestDurableRunsOpenHistory(t *testing.T) {
	newRuns := func(pg config.PostgresConfig, open func(context.Context, history.Options) (postgresStore, error)) (*DurableRuns, *recordedWaits) {
		d := newDurableRuns(pg, nil, testNamespace, nil)
		waits := &recordedWaits{}
		d.wait, d.openPostgres = waits.wait, open
		return d, waits
	}
	failing := func(times int, then postgresStore) (func(context.Context, history.Options) (postgresStore, error), *[]history.Options) {
		var seen []history.Options
		return func(_ context.Context, opts history.Options) (postgresStore, error) {
			seen = append(seen, opts)
			if len(seen) <= times {
				return nil, errors.New("connection refused")
			}
			return then, nil
		}, &seen
	}

	t.Run("memory without a DSN", func(t *testing.T) {
		d, waits := newRuns(config.PostgresConfig{}, func(context.Context, history.Options) (postgresStore, error) {
			t.Fatal("no database is configured")
			return nil, nil
		})
		store, closeStore, err := d.openHistory(context.Background())
		require.NoError(t, err)
		assert.IsType(t, &history.Memory{}, store)
		closeStore()
		assert.Empty(t, waits.all())
	})

	t.Run("a configured database is waited for, with backoff capped at 8s", func(t *testing.T) {
		pg := fakePostgres{Memory: history.NewMemory(), closed: make(chan struct{})}
		open, seen := failing(5, pg)
		d, waits := newRuns(config.PostgresConfig{DSN: "postgres://muster@db/muster", MigrateDSN: "postgres://owner@db/muster"}, open)
		store, closeStore, err := d.openHistory(context.Background())
		require.NoError(t, err)
		assert.Equal(t, pg, store)
		assert.Equal(t, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 8 * time.Second}, waits.all())
		require.Len(t, *seen, 6)
		assert.Equal(t, history.Options{DSN: "postgres://muster@db/muster", MigrateDSN: "postgres://owner@db/muster"}, (*seen)[0])
		closeStore()
		<-pg.closed
	})

	t.Run("a schema newer than this build ends the wait", func(t *testing.T) {
		d, waits := newRuns(config.PostgresConfig{DSN: "postgres://muster@db/muster"}, func(context.Context, history.Options) (postgresStore, error) {
			return nil, fmt.Errorf("migrating: %w", history.ErrSchemaNewer)
		})
		_, _, err := d.openHistory(context.Background())
		require.ErrorIs(t, err, history.ErrSchemaNewer)
		assert.Empty(t, waits.all())
	})

	t.Run("stopping ends the wait", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		open, _ := failing(1, nil)
		d, _ := newRuns(config.PostgresConfig{DSN: "postgres://muster@db/muster"}, open)
		_, _, err := d.openHistory(ctx)
		require.ErrorIs(t, err, context.Canceled)
	})
}

// termCache is a fake cache whose Start blocks, as a real cache's does, and
// tells the test when a term started and what the Lease said when it ended.
type termCache struct {
	*informertest.FakeInformers
	started chan struct{}
	stopped func()
}

func (c termCache) Start(ctx context.Context) error {
	close(c.started)
	<-ctx.Done()
	c.stopped()
	return nil
}

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, musterv1alpha1.AddToScheme(scheme))
	return scheme
}

func leaseHolder(t *testing.T, leases coordinationv1.LeasesGetter) string {
	t.Helper()
	lease, err := leases.Leases(testNamespace).Get(context.Background(), leaseName, metav1.GetOptions{})
	if err != nil || lease.Spec.HolderIdentity == nil {
		return ""
	}
	return *lease.Spec.HolderIdentity
}

// newLeadingRuns returns DurableRuns on a fake API server whose terms run
// on termCaches; caches returns them in order, failing for a nil entry.
func newLeadingRuns(t *testing.T, caches ...*termCache) (*DurableRuns, coordinationv1.LeasesGetter, *recordedWaits) {
	t.Helper()
	leases := fake.NewClientset().CoordinationV1()
	elector, err := newElector(leases, testNamespace, testIdentity, 2*time.Second, time.Second, 100*time.Millisecond)
	require.NoError(t, err)
	scheme := testScheme(t)
	d := newDurableRuns(config.PostgresConfig{}, ctrlfake.NewClientBuilder().WithScheme(scheme).Build(), testNamespace, elector)
	waits := &recordedWaits{}
	d.wait = waits.wait
	var mu sync.Mutex
	d.newCache = func() (ctrlcache.Cache, error) {
		mu.Lock()
		defer mu.Unlock()
		require.NotEmpty(t, caches, "a term too many")
		next := caches[0]
		caches = caches[1:]
		if next == nil {
			return nil, errors.New("no cache today")
		}
		next.FakeInformers = &informertest.FakeInformers{Scheme: scheme}
		return *next, nil
	}
	return d, leases, waits
}

func TestDurableRunsLeadAndReleaseTheLeaseOnlyAfterTheControllerStopped(t *testing.T) {
	holderAtStop := make(chan string, 1)
	var leases coordinationv1.LeasesGetter
	cache := &termCache{started: make(chan struct{}), stopped: func() { holderAtStop <- leaseHolder(t, leases) }}
	d, l, _ := newLeadingRuns(t, cache)
	leases = l

	d.Start(context.Background())
	<-cache.started
	assert.Equal(t, testIdentity, leaseHolder(t, leases))
	_, leads := d.elector.Term()
	assert.True(t, leads)

	d.Stop()
	assert.Equal(t, testIdentity, <-holderAtStop, "the term's cache stopped while this replica still held the Lease")
	assert.Empty(t, leaseHolder(t, leases), "the Lease is released once the term stopped")
	assert.NoError(t, d.Err())
}

func TestDurableRunsRetryATermThatCannotWatch(t *testing.T) {
	cache := &termCache{started: make(chan struct{}), stopped: func() {}}
	d, leases, waits := newLeadingRuns(t, nil, cache)

	d.Start(context.Background())
	<-cache.started
	assert.Equal(t, []time.Duration{time.Second}, waits.all())
	assert.Equal(t, testIdentity, leaseHolder(t, leases), "the replica keeps the Lease while it retries")
	d.Stop()
}

func TestDurableRunsFailOnASchemaNewerThanThisBuild(t *testing.T) {
	d, leases, _ := newLeadingRuns(t)
	d.postgres.DSN = "postgres://muster@db/muster"
	d.openPostgres = func(context.Context, history.Options) (postgresStore, error) {
		return nil, history.ErrSchemaNewer
	}

	d.Start(context.Background())
	<-d.Failed()
	require.ErrorIs(t, d.Err(), history.ErrSchemaNewer)
	d.Stop()
	assert.Empty(t, leaseHolder(t, leases), "a replica without its history never campaigns")
}

func TestDurableRunsStoppedWhileWaitingForTheDatabaseDoNotFail(t *testing.T) {
	d, _, _ := newLeadingRuns(t)
	d.postgres.DSN = "postgres://muster@db/muster"
	attempted := make(chan struct{})
	var once sync.Once
	d.openPostgres = func(context.Context, history.Options) (postgresStore, error) {
		once.Do(func() { close(attempted) })
		return nil, errors.New("connection refused")
	}
	d.wait = waitFor

	d.Start(context.Background())
	<-attempted
	d.Stop()
	assert.NoError(t, d.Err())
}

func TestNilDurableRunsDoNothing(t *testing.T) {
	var d *DurableRuns
	d.Start(context.Background())
	d.Stop()
	assert.Nil(t, d.Failed())
	assert.NoError(t, d.Err())
}

func TestNewDurableRuns(t *testing.T) {
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, os.WriteFile(kubeconfig, []byte(`apiVersion: v1
kind: Config
clusters: [{name: c, cluster: {server: "https://127.0.0.1:1"}}]
users: [{name: u, user: {token: t}}]
contexts: [{name: c, context: {cluster: c, user: u}}]
current-context: c
`), 0o600))
	t.Setenv("KUBECONFIG", kubeconfig)
	t.Setenv(envPodName, "muster-5c6d-xyz12")
	t.Setenv(envLeaseDuration, "")
	t.Setenv(envRenewDeadline, "")
	t.Setenv(envRetryPeriod, "")
	client := ctrlfake.NewClientBuilder().WithScheme(testScheme(t)).Build()

	t.Run("a replica named after its pod, with a cache covering muster and organization namespaces", func(t *testing.T) {
		d, err := NewDurableRuns(config.MusterConfig{}, client, testNamespace)
		require.NoError(t, err)
		assert.Equal(t, "muster-5c6d-xyz12", d.elector.Identity())
		cache, err := d.newCache()
		require.NoError(t, err)
		assert.NotNil(t, cache)
	})

	t.Run("a DSN that does not parse stops the start", func(t *testing.T) {
		_, err := NewDurableRuns(config.MusterConfig{Procedures: config.ProceduresConfig{Postgres: config.PostgresConfig{DSN: "postgres://%zz"}}}, client, testNamespace)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "procedures.postgres.dsn")
	})

	t.Run("a lease duration of no whole seconds stops the start", func(t *testing.T) {
		t.Setenv(envLeaseDuration, "1500ms")
		_, err := NewDurableRuns(config.MusterConfig{}, client, testNamespace)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "whole number of seconds")
	})
}
