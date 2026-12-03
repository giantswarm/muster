package config

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/giantswarm/muster/v5/pkg/logging"
)

// The environment variables the database's DSNs fall back to when the
// configuration names none. The integration test harness sets them.
const (
	EnvDatabaseDSN        = "MUSTER_POSTGRES_DSN"
	EnvDatabaseMigrateDSN = "MUSTER_POSTGRES_MIGRATE_DSN"
)

// DefaultWorkflowRunRetention is how long ended workflow runs and their
// history are kept when workflowRuns.retention is unset: 30 days.
const DefaultWorkflowRunRetention = 30 * 24 * time.Hour

// DatabaseConfig names muster's Postgres database: the role muster runs as,
// and optionally the role that owns the schema and applies its migrations.
// Without a DSN, muster keeps its workflow runs in memory: one replica only,
// and runs are lost when it restarts.
type DatabaseConfig struct {
	// DSN connects as muster's runtime role. Prefer DSNFile in production.
	// Without either, MUSTER_POSTGRES_DSN.
	DSN string `yaml:"dsn,omitempty"`
	// DSNFile is a file holding the DSN, such as a mounted Secret key.
	DSNFile string `yaml:"dsnFile,omitempty"`

	// MigrateDSN connects as the role that owns the schema: it applies the
	// migrations at start and maintains the monthly partitions, and muster's
	// runtime role then creates nothing. Without it, the runtime role does
	// both. Without MigrateDSNFile either, MUSTER_POSTGRES_MIGRATE_DSN.
	MigrateDSN string `yaml:"migrateDsn,omitempty"`
	// MigrateDSNFile is a file holding MigrateDSN. A file that does not
	// exist means no migrate DSN: the chart mounts the Secret key optionally.
	MigrateDSNFile string `yaml:"migrateDsnFile,omitempty"`
}

// WorkflowRunsConfig configures how muster keeps Workflow runs.
type WorkflowRunsConfig struct {
	// Retention is how long ended runs and their history are kept, a Go
	// duration (default 720h, 30 days). Open runs are never deleted.
	Retention string `yaml:"retention,omitempty"`
}

// RetentionDuration is the configured retention, DefaultWorkflowRunRetention
// when unset.
func (c WorkflowRunsConfig) RetentionDuration() (time.Duration, error) {
	if c.Retention == "" {
		return DefaultWorkflowRunRetention, nil
	}
	d, err := time.ParseDuration(c.Retention)
	if err != nil {
		return 0, fmt.Errorf("workflowRuns.retention: %w", err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("workflowRuns.retention must be positive, got %s", c.Retention)
	}
	return d, nil
}

// resolveDatabase reads the DSN files and falls back to the environment for a
// DSN the configuration does not give. A DSN file that is empty is an error:
// a configured database is never replaced by memory.
func resolveDatabase(p *DatabaseConfig) error {
	if p.DSN == "" && p.DSNFile != "" {
		dsn, err := readDatabaseDSN(p.DSNFile)
		if err != nil {
			return fmt.Errorf("postgres.dsnFile: %w", err)
		}
		p.DSN = dsn
		logging.Info("ConfigLoader", "Loaded the Postgres DSN from file")
	}
	if p.MigrateDSN == "" && p.MigrateDSNFile != "" {
		dsn, err := readDatabaseDSN(p.MigrateDSNFile)
		switch {
		case errors.Is(err, os.ErrNotExist):
			logging.Info("ConfigLoader", "No Postgres migrate DSN at %s: muster's runtime role applies the schema", p.MigrateDSNFile)
		case err != nil:
			return fmt.Errorf("postgres.migrateDsnFile: %w", err)
		default:
			p.MigrateDSN = dsn
			logging.Info("ConfigLoader", "Loaded the Postgres migrate DSN from file")
		}
	}
	if p.DSN == "" {
		p.DSN = os.Getenv(EnvDatabaseDSN)
	}
	if p.MigrateDSN == "" {
		p.MigrateDSN = os.Getenv(EnvDatabaseMigrateDSN)
	}
	if p.MigrateDSN != "" && p.DSN == "" {
		return errors.New("postgres: a migrate DSN needs the DSN of muster's runtime role (dsn, dsnFile or " + EnvDatabaseDSN + ")")
	}
	return nil
}

// readDatabaseDSN reads a DSN from path and refuses an empty one.
func readDatabaseDSN(path string) (string, error) {
	dsn, err := readSecretFile(path)
	if err != nil {
		return "", err
	}
	if dsn == "" {
		return "", fmt.Errorf("%s is empty", path)
	}
	return dsn, nil
}
