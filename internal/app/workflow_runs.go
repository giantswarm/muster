package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/giantswarm/muster/v5/internal/clock"
	"github.com/giantswarm/muster/v5/internal/config"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
	"github.com/giantswarm/muster/v5/pkg/logging"
)

// Waiting for the run store's database at start: a configured database is
// never replaced by memory, so muster waits for it, and gives up -- its start
// fails -- after runStoreAttempts.
const (
	runStoreAttempts       = 8
	runStoreInitialBackoff = time.Second
	runStoreMaxBackoff     = 30 * time.Second
)

// openWorkflowRunStore returns the store of Workflow runs: Postgres when
// postgres names a DSN, memory otherwise.
func openWorkflowRunStore(ctx context.Context, pg config.DatabaseConfig) (runstore.Store, error) {
	if pg.DSN == "" {
		logging.Info("Services", "No Postgres database is configured (postgres.dsn): Workflow runs are kept in memory by this replica, and lost when it restarts")
		return runstore.NewMemory(), nil
	}
	for _, dsn := range []struct{ name, value string }{{"postgres.dsn", pg.DSN}, {"postgres.migrateDsn", pg.MigrateDSN}} {
		if dsn.value == "" {
			continue
		}
		// pgx leaves the password out of its parse errors.
		if _, err := pgxpool.ParseConfig(dsn.value); err != nil {
			return nil, fmt.Errorf("%s: %w", dsn.name, err)
		}
	}
	opts := runstore.PostgresOptions{DSN: pg.DSN, MigrateDSN: pg.MigrateDSN, Now: clock.Now}
	backoff := runStoreInitialBackoff
	for attempt := 1; ; attempt++ {
		store, err := runstore.OpenPostgres(ctx, opts)
		if err == nil {
			logging.Info("Services", "The workflow run store's database answered (attempt %d, migrate role: %t)", attempt, pg.MigrateDSN != "")
			return store, nil
		}
		if errors.Is(err, runstore.ErrSchemaNewer) || attempt == runStoreAttempts {
			return nil, fmt.Errorf("failed to open the workflow run store (%d attempts): %w", attempt, err)
		}
		logging.Warn("Services", "The workflow run store's database did not answer (attempt %d), retrying in %s: %v", attempt, backoff, err)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
		backoff = min(backoff*2, runStoreMaxBackoff)
	}
}
