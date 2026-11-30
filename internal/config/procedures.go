package config

import (
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/giantswarm/muster/v5/pkg/logging"
)

// The environment variables the Postgres DSNs fall back to when the
// configuration names none. The integration test harness sets them.
const (
	EnvPostgresDSN        = "MUSTER_POSTGRES_DSN"
	EnvPostgresMigrateDSN = "MUSTER_POSTGRES_MIGRATE_DSN"
)

// ObservationsConfig bounds the source's suggested interval. YAML durations
// use Go units, for example 30s or 10m.
type ObservationsConfig struct {
	Interval struct {
		Min time.Duration `yaml:"min,omitempty"`
		Max time.Duration `yaml:"max,omitempty"`
	} `yaml:"interval,omitempty"`
}

// ProceduresConfig configures durable runs: Procedures and their
// ProcedureRuns, driven by the replica that holds the Lease muster in
// muster's namespace.
type ProceduresConfig struct {
	// Enabled turns durable runs on; unset is on. They run in Kubernetes
	// mode only: Procedures and ProcedureRuns are custom resources.
	Enabled *bool `yaml:"enabled,omitempty"`

	// Postgres is the database that keeps the runs' history and every
	// accepted revision of a Procedure. Without one, both are kept in memory
	// and lost when muster restarts.
	Postgres PostgresConfig `yaml:"postgres,omitempty"`

	// DryRun configures dry-run behaviour for durable Procedures.
	DryRun DryRunConfig `yaml:"dryRun,omitempty"`
}

// DryRunConfig configures dry-run mode for durable Procedures.
type DryRunConfig struct {
	// TrustedServers lists the MCPServer names whose readOnlyHint annotation
	// a dry run trusts. Tools on any other server count as writes during a
	// dry run, whatever they declare.
	TrustedServers []string `yaml:"trustedServers,omitempty"`
}

// IsEnabled reports whether durable runs are on.
func (c ProceduresConfig) IsEnabled() bool {
	return c.Enabled == nil || *c.Enabled
}

// PostgresConfig names the history database: the role muster runs as, and
// optionally the role that owns the schema and applies its migrations.
type PostgresConfig struct {
	// DSN connects as muster's runtime role, which inserts and selects
	// history rows. Prefer DSNFile in production. Without either,
	// MUSTER_POSTGRES_DSN.
	DSN string `yaml:"dsn,omitempty"`
	// DSNFile is a file holding the DSN, such as a mounted Secret key.
	DSNFile string `yaml:"dsnFile,omitempty"`

	// MigrateDSN connects as the role that owns the schema and applies its
	// migrations at start; muster's runtime role then creates nothing. Without
	// it, the runtime role applies them. Without MigrateDSNFile either,
	// MUSTER_POSTGRES_MIGRATE_DSN.
	MigrateDSN string `yaml:"migrateDsn,omitempty"`
	// MigrateDSNFile is a file holding MigrateDSN. A file that does not
	// exist means no migrate DSN: the chart mounts the Secret key optionally.
	MigrateDSNFile string `yaml:"migrateDsnFile,omitempty"`
}

// resolvePostgres reads the DSN files and falls back to the environment for a
// DSN the configuration does not give. A DSN file that is empty is an error: a
// configured database is never replaced by memory.
func resolvePostgres(p *PostgresConfig) error {
	if p.DSN == "" && p.DSNFile != "" {
		dsn, err := readDSNFile(p.DSNFile)
		if err != nil {
			return fmt.Errorf("procedures.postgres.dsnFile: %w", err)
		}
		p.DSN = dsn
		logging.Info("ConfigLoader", "Loaded the Postgres DSN from file")
	}
	if p.MigrateDSN == "" && p.MigrateDSNFile != "" {
		dsn, err := readDSNFile(p.MigrateDSNFile)
		switch {
		case errors.Is(err, os.ErrNotExist):
			logging.Info("ConfigLoader", "No Postgres migrate DSN at %s: muster's runtime role applies the history schema", p.MigrateDSNFile)
		case err != nil:
			return fmt.Errorf("procedures.postgres.migrateDsnFile: %w", err)
		default:
			p.MigrateDSN = dsn
			logging.Info("ConfigLoader", "Loaded the Postgres migrate DSN from file")
		}
	}
	if p.DSN == "" {
		p.DSN = os.Getenv(EnvPostgresDSN)
	}
	if p.MigrateDSN == "" {
		p.MigrateDSN = os.Getenv(EnvPostgresMigrateDSN)
	}
	if p.MigrateDSN != "" && p.DSN == "" {
		return errors.New("procedures.postgres: a migrate DSN needs the DSN of muster's runtime role (dsn, dsnFile or " + EnvPostgresDSN + ")")
	}
	return nil
}

// readDSNFile reads a DSN from path and refuses an empty one.
func readDSNFile(path string) (string, error) {
	dsn, err := readSecretFile(path)
	if err != nil {
		return "", err
	}
	if dsn == "" {
		return "", fmt.Errorf("%s is empty", path)
	}
	return dsn, nil
}
