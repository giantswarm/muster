package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	coordinationv1 "k8s.io/client-go/kubernetes/typed/coordination/v1"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/giantswarm/muster/v5/internal/clock"
	"github.com/giantswarm/muster/v5/internal/config"
	"github.com/giantswarm/muster/v5/internal/durable/history"
	"github.com/giantswarm/muster/v5/internal/durable/leader"
	"github.com/giantswarm/muster/v5/internal/durable/runs"
	"github.com/giantswarm/muster/v5/pkg/logging"
	"github.com/giantswarm/muster/v5/pkg/observability"
)

const durableRunsSubsystem = "DurableRuns"

// leaseName is the Lease in muster's namespace that elects the one replica
// driving durable runs.
const leaseName = "muster"

// The environment that names this replica as the Lease's holder, in order:
// the pod's name (the chart sets it), an explicit replica id, else
// <hostname>-<pid>.
const (
	envPodName   = "K8S_POD_NAME"
	envReplicaID = "MUSTER_REPLICA_ID"
)

// The environment knobs of the election's timing, each a Go duration.
const (
	envLeaseDuration = "MUSTER_LEADER_LEASE_DURATION"
	envRenewDeadline = "MUSTER_LEADER_RENEW_DEADLINE"
	envRetryPeriod   = "MUSTER_LEADER_RETRY_PERIOD"
)

// The first connection to the history database is retried with this
// backoff, the cadence of muster's other stores.
const (
	historyInitialBackoff = time.Second
	historyMaxBackoff     = 8 * time.Second
)

// historyStore keeps the runs' history and the Procedures' accepted
// revisions.
type historyStore interface {
	history.Store
	history.RevisionStore
}

// postgresStore is a historyStore with connections to release.
type postgresStore interface {
	historyStore
	Close()
}

// DurableRuns drives the Procedures, ProcedureRuns, Triggers and Queues of
// muster's namespace and each configured organization principal's namespace on
// the replica that holds the Lease. It opens the history first, waiting for a
// configured database for as long as it takes, then campaigns for the Lease;
// each term watches those resources through a cache of its own and stops,
// cache included, before the Lease is released.
type DurableRuns struct {
	namespace    string
	postgres     config.PostgresConfig
	dryRun       config.DryRunConfig
	observations config.ObservationsConfig
	client       ctrlclient.Client
	elector      *leader.Elector
	meter        metric.Meter

	// newCache returns the cache one term watches Procedures and
	// ProcedureRuns through.
	newCache func() (ctrlcache.Cache, error)
	// openPostgres connects to the history database and applies its schema.
	openPostgres func(context.Context, history.Options) (postgresStore, error)
	// wait pauses between attempts, or returns ctx's error.
	wait func(context.Context, time.Duration) error

	cancel context.CancelFunc
	done   chan struct{}

	failOnce sync.Once
	failed   chan struct{}
	err      error
}

// NewDurableRuns returns the durable runs of namespace, read and written
// through client. It refuses a DSN that does not parse and election timings
// that do not fit together, so a misconfiguration stops the start.
func NewDurableRuns(cfg config.MusterConfig, client ctrlclient.Client, namespace string) (*DurableRuns, error) {
	if err := validateDSNs(cfg.Procedures.Postgres); err != nil {
		return nil, err
	}
	restConfig, err := ctrl.GetConfig()
	if err != nil {
		return nil, fmt.Errorf("durable runs need the Kubernetes API: %w", err)
	}
	lease, renew, retry := leaderTimings()
	// A Lease request that outlasts the renew deadline is of no use to the
	// election; bounding it also bounds the release at shutdown.
	leaseConfig := rest.CopyConfig(restConfig)
	leaseConfig.Timeout = renew
	leases, err := coordinationv1.NewForConfig(leaseConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create the Lease client: %w", err)
	}
	elector, err := newElector(leases, namespace, replicaIdentity(os.Getenv, os.Hostname, os.Getpid()), lease, renew, retry)
	if err != nil {
		return nil, err
	}
	d := newDurableRuns(cfg.Procedures.Postgres, client, namespace, elector)
	d.dryRun = cfg.Procedures.DryRun
	d.observations = cfg.Observations
	d.newCache = func() (ctrlcache.Cache, error) {
		// Watch muster's own namespace and every configured organization
		// principal's, and no other: another muster's runs stay its own.
		return ctrlcache.New(restConfig, ctrlcache.Options{
			Scheme:            client.Scheme(),
			Mapper:            client.RESTMapper(),
			DefaultNamespaces: durableNamespaces(namespace, cfg.Aggregator.OAuth.Server.OrganizationPrincipals),
		})
	}
	return d, nil
}

// newDurableRuns returns DurableRuns over an elector, with the production
// history database and pauses; NewDurableRuns adds the cache.
func newDurableRuns(pg config.PostgresConfig, client ctrlclient.Client, namespace string, elector *leader.Elector) *DurableRuns {
	return &DurableRuns{
		namespace:    namespace,
		postgres:     pg,
		client:       client,
		elector:      elector,
		meter:        otel.Meter(observability.TracerName),
		openPostgres: openPostgres,
		wait:         waitFor,
		failed:       make(chan struct{}),
	}
}

// newElector returns the elector of the Lease muster in namespace, its
// metrics exported and its decisions logged.
func newElector(leases coordinationv1.LeasesGetter, namespace, identity string, lease, renew, retry time.Duration) (*leader.Elector, error) {
	elector, err := leader.New(leader.Config{
		Client:        leases,
		Namespace:     namespace,
		Name:          leaseName,
		Identity:      identity,
		LeaseDuration: lease,
		RenewDeadline: renew,
		RetryPeriod:   retry,
		OnDecision:    logLeaderDecision(namespace, identity),
	})
	if err != nil {
		return nil, fmt.Errorf("durable runs: %w", err)
	}
	if err := elector.Instrument(otel.Meter(observability.TracerName)); err != nil {
		return nil, fmt.Errorf("durable runs: %w", err)
	}
	return elector, nil
}

// logLeaderDecision logs each of this replica's leadership decisions.
func logLeaderDecision(namespace, identity string) func(leader.Decision, string) {
	return func(d leader.Decision, detail string) {
		attrs := []slog.Attr{slog.String("lease", namespace+"/"+leaseName), slog.String("identity", identity)}
		if detail != "" {
			attrs = append(attrs, slog.String("detail", detail))
		}
		switch d {
		case leader.Acquired:
			logging.InfoWithAttrs(durableRunsSubsystem, "This replica leads durable runs", attrs...)
		case leader.Released:
			logging.InfoWithAttrs(durableRunsSubsystem, "This replica stopped leading durable runs and released the Lease", attrs...)
		default:
			logging.WarnWithAttrs(durableRunsSubsystem, "Leadership of durable runs: "+string(d), attrs...)
		}
	}
}

// Start opens the history and campaigns for the Lease in the background,
// until Stop. A database whose history schema is newer than this build
// fails the durable runs: Failed is closed and Err says why.
func (d *DurableRuns) Start(ctx context.Context) {
	if d == nil {
		return
	}
	ctx, d.cancel = context.WithCancel(ctx)
	d.done = make(chan struct{})
	go func() {
		defer close(d.done)
		d.run(ctx)
	}()
	logging.Info(durableRunsSubsystem, "Durable runs started in namespace %s as %s", d.namespace, d.elector.Identity())
}

// Stop stops leading, waits for the controller and its cache to stop and
// releases the Lease, then closes the history.
func (d *DurableRuns) Stop() {
	if d == nil || d.cancel == nil {
		return
	}
	d.cancel()
	<-d.done
	logging.Info(durableRunsSubsystem, "Durable runs stopped")
}

// Failed is closed once the durable runs failed for good; nil for none.
func (d *DurableRuns) Failed() <-chan struct{} {
	if d == nil {
		return nil
	}
	return d.failed
}

// Err says why the durable runs failed, once Failed is closed.
func (d *DurableRuns) Err() error {
	select {
	case <-d.Failed():
		return d.err
	default:
		return nil
	}
}

func (d *DurableRuns) fail(err error) {
	d.failOnce.Do(func() {
		d.err = err
		logging.Error(durableRunsSubsystem, err, "Durable runs failed")
		close(d.failed)
	})
}

// run opens the history and then campaigns until ctx ends.
func (d *DurableRuns) run(ctx context.Context) {
	store, closeStore, err := d.openHistory(ctx)
	if err != nil {
		if ctx.Err() == nil {
			d.fail(err)
		}
		return
	}
	defer closeStore()
	controller, err := runs.New(runs.Config{
		Client:               d.client,
		MinPollInterval:      d.observations.Interval.Min,
		MaxPollInterval:      d.observations.Interval.Max,
		DryRunTrustedServers: d.dryRun.TrustedServers,
		Namespace:            d.namespace,
		History:              store,
		Revisions:            runs.HistoryRevisions{Store: store},
		Tools:                runs.APITools{},
		Fence:                d.elector.Fence(),
		// The process clock is what "now" is for runs: when their waits
		// began, when their deadlines pass, when they poll next. A test
		// harness freezes and advances it, and its idle verb waits on the
		// work Track and the busy probe report. Leader election, the fence
		// and error backoff stay on wall time.
		Clock:     clock.Process(),
		Track:     clock.Track,
		BusyProbe: clock.RegisterBusyProbe,
		Meter:     d.meter,
	})
	if err != nil {
		d.fail(fmt.Errorf("failed to create the durable-run controller: %w", err))
		return
	}
	d.elector.Run(ctx, func(ctx context.Context) { d.lead(ctx, controller) })
}

// lead drives the runs for one term, until ctx ends because the Lease was
// lost or muster stops. A term that cannot watch the runs tries again with
// backoff rather than give the Lease up to campaign at once.
func (d *DurableRuns) lead(ctx context.Context, controller *runs.Controller) {
	backoff := historyInitialBackoff
	for {
		err := d.term(ctx, controller)
		if ctx.Err() != nil {
			return
		}
		logging.WarnWithAttrs(durableRunsSubsystem, "Durable runs stopped while this replica leads, retrying",
			slog.Duration("retry_in", backoff), slog.String("error", fmt.Sprint(err)))
		if d.wait(ctx, backoff) != nil {
			return
		}
		backoff = min(backoff*2, historyMaxBackoff)
	}
}

// term starts a cache of Procedures and ProcedureRuns, runs the controller
// on it and returns once both stopped.
func (d *DurableRuns) term(ctx context.Context, controller *runs.Controller) error {
	cache, err := d.newCache()
	if err != nil {
		return fmt.Errorf("failed to create the durable-run cache: %w", err)
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	cacheDone := make(chan error, 1)
	go func() {
		cacheDone <- cache.Start(ctx)
		// A cache that stops on its own stops the controller with it.
		stop()
	}()
	runErr := controller.Run(ctx, cache)
	stop()
	cacheErr := <-cacheDone
	if err := errors.Join(runErr, cacheErr); err != nil {
		return err
	}
	return errors.New("the durable-run cache stopped")
}

// openHistory returns the store of the runs' history and the Procedures'
// revisions and the function that closes it. With a DSN it is Postgres: a
// configured database is never replaced by memory, so its first connection
// is retried with backoff until it answers or ctx ends. Only a schema newer
// than this build ends the wait with an error. Without a DSN it is memory.
func (d *DurableRuns) openHistory(ctx context.Context) (historyStore, func(), error) {
	if d.postgres.DSN == "" {
		logging.Warn(durableRunsSubsystem, "No Postgres database is configured (procedures.postgres): the history of durable runs and the revisions of Procedures are kept in memory and lost when muster restarts")
		return history.NewMemory(), func() {}, nil
	}
	opts := history.Options{DSN: d.postgres.DSN, MigrateDSN: d.postgres.MigrateDSN}
	backoff := historyInitialBackoff
	for attempt := 1; ; attempt++ {
		store, err := d.openPostgres(ctx, opts)
		if err == nil {
			logging.InfoWithAttrs(durableRunsSubsystem, "The history database of durable runs answered",
				slog.Int("attempts", attempt), slog.Bool("migrate_role", opts.MigrateDSN != ""))
			return store, store.Close, nil
		}
		if errors.Is(err, history.ErrSchemaNewer) {
			return nil, nil, fmt.Errorf("refusing to drive durable runs: %w", err)
		}
		logging.WarnWithAttrs(durableRunsSubsystem, "The history database of durable runs did not answer, retrying",
			slog.Int("attempt", attempt), slog.Duration("retry_in", backoff), slog.String("error", err.Error()))
		if waitErr := d.wait(ctx, backoff); waitErr != nil {
			return nil, nil, fmt.Errorf("waiting for the history database (%d attempts, last error: %v): %w", attempt, err, waitErr)
		}
		backoff = min(backoff*2, historyMaxBackoff)
	}
}

// openPostgres opens the Postgres history store.
func openPostgres(ctx context.Context, opts history.Options) (postgresStore, error) {
	store, err := history.OpenPostgres(ctx, opts)
	if err != nil {
		return nil, err
	}
	return store, nil
}

// validateDSNs refuses a DSN that does not parse: no wait makes it connect.
// pgx leaves the password out of its parse errors.
func validateDSNs(pg config.PostgresConfig) error {
	for _, dsn := range []struct{ name, value string }{
		{"procedures.postgres.dsn", pg.DSN},
		{"procedures.postgres.migrateDsn", pg.MigrateDSN},
	} {
		if dsn.value == "" {
			continue
		}
		if _, err := pgxpool.ParseConfig(dsn.value); err != nil {
			return fmt.Errorf("%s: %w", dsn.name, err)
		}
	}
	return nil
}

// leaderTimings reads the election's timing from the environment, with the
// leader package's defaults.
func leaderTimings() (lease, renew, retry time.Duration) {
	return config.DurationFromEnv(envLeaseDuration, leader.DefaultLeaseDuration),
		config.DurationFromEnv(envRenewDeadline, leader.DefaultRenewDeadline),
		config.DurationFromEnv(envRetryPeriod, leader.DefaultRetryPeriod)
}

// replicaIdentity names this replica as the Lease's holder: the pod's name,
// else MUSTER_REPLICA_ID, else <hostname>-<pid>, so two processes on one host
// differ too.
func replicaIdentity(getenv func(string) string, hostname func() (string, error), pid int) string {
	for _, name := range []string{envPodName, envReplicaID} {
		if v := getenv(name); v != "" {
			return v
		}
	}
	host, err := hostname()
	if err != nil || host == "" {
		host = "muster"
	}
	return host + "-" + strconv.Itoa(pid)
}

// waitFor pauses for d or until ctx ends, whichever comes first.
func waitFor(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
