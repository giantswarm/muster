package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func loadProceduresConfig(t *testing.T, yaml string) (MusterConfig, error) {
	t.Helper()
	dir := t.TempDir()
	if yaml != "" {
		require.NoError(t, os.WriteFile(filepath.Join(dir, configFileName), []byte(yaml), 0o600))
	}
	return LoadConfig(dir)
}

func writeDSNFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "dsn")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func TestProceduresEnabled(t *testing.T) {
	t.Setenv(EnvPostgresDSN, "")
	t.Setenv(EnvPostgresMigrateDSN, "")

	cases := []struct {
		name string
		yaml string
		want bool
	}{
		{name: "without a config file", yaml: "", want: true},
		{name: "without a procedures section", yaml: "namespace: muster\n", want: true},
		{name: "a section that leaves it unset", yaml: "procedures:\n  postgres:\n    dsn: postgres://h/db\n", want: true},
		{name: "on", yaml: "procedures:\n  enabled: true\n", want: true},
		{name: "off", yaml: "procedures:\n  enabled: false\n", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadProceduresConfig(t, tc.yaml)
			require.NoError(t, err)
			assert.Equal(t, tc.want, cfg.Procedures.IsEnabled())
		})
	}

	assert.True(t, ProceduresConfig{}.IsEnabled(), "a zero value is on")
}

func TestProceduresPostgresDSN(t *testing.T) {
	t.Run("none gives none", func(t *testing.T) {
		t.Setenv(EnvPostgresDSN, "")
		t.Setenv(EnvPostgresMigrateDSN, "")
		cfg, err := loadProceduresConfig(t, "")
		require.NoError(t, err)
		assert.Empty(t, cfg.Procedures.Postgres.DSN)
		assert.Empty(t, cfg.Procedures.Postgres.MigrateDSN)
	})

	t.Run("the environment without a config file", func(t *testing.T) {
		t.Setenv(EnvPostgresDSN, "postgres://env/db")
		t.Setenv(EnvPostgresMigrateDSN, "postgres://env-owner/db")
		cfg, err := loadProceduresConfig(t, "")
		require.NoError(t, err)
		assert.Equal(t, "postgres://env/db", cfg.Procedures.Postgres.DSN)
		assert.Equal(t, "postgres://env-owner/db", cfg.Procedures.Postgres.MigrateDSN)
	})

	t.Run("an inline DSN wins over its file and the environment", func(t *testing.T) {
		t.Setenv(EnvPostgresDSN, "postgres://env/db")
		t.Setenv(EnvPostgresMigrateDSN, "")
		file := writeDSNFile(t, "postgres://file/db\n")
		cfg, err := loadProceduresConfig(t, "procedures:\n  postgres:\n    dsn: postgres://inline/db\n    dsnFile: "+file+"\n")
		require.NoError(t, err)
		assert.Equal(t, "postgres://inline/db", cfg.Procedures.Postgres.DSN)
	})

	t.Run("a file wins over the environment and is trimmed", func(t *testing.T) {
		t.Setenv(EnvPostgresDSN, "postgres://env/db")
		t.Setenv(EnvPostgresMigrateDSN, "postgres://env-owner/db")
		dsn := writeDSNFile(t, "postgres://file/db\n")
		migrate := writeDSNFile(t, "postgres://file-owner/db\n")
		cfg, err := loadProceduresConfig(t, "procedures:\n  postgres:\n    dsnFile: "+dsn+"\n    migrateDsnFile: "+migrate+"\n")
		require.NoError(t, err)
		assert.Equal(t, "postgres://file/db", cfg.Procedures.Postgres.DSN)
		assert.Equal(t, "postgres://file-owner/db", cfg.Procedures.Postgres.MigrateDSN)
	})

	t.Run("a DSN file that is missing is an error", func(t *testing.T) {
		t.Setenv(EnvPostgresDSN, "postgres://env/db")
		_, err := loadProceduresConfig(t, "procedures:\n  postgres:\n    dsnFile: "+filepath.Join(t.TempDir(), "absent")+"\n")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "procedures.postgres.dsnFile")
	})

	t.Run("a DSN file that is empty is an error, never memory", func(t *testing.T) {
		t.Setenv(EnvPostgresDSN, "")
		_, err := loadProceduresConfig(t, "procedures:\n  postgres:\n    dsnFile: "+writeDSNFile(t, "\n")+"\n")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "is empty")
	})

	t.Run("a migrate DSN file that is missing is no migrate DSN", func(t *testing.T) {
		t.Setenv(EnvPostgresMigrateDSN, "")
		cfg, err := loadProceduresConfig(t, "procedures:\n  postgres:\n    dsn: postgres://inline/db\n    migrateDsnFile: "+filepath.Join(t.TempDir(), "absent")+"\n")
		require.NoError(t, err)
		assert.Empty(t, cfg.Procedures.Postgres.MigrateDSN)
	})

	t.Run("a migrate DSN file that is empty is an error", func(t *testing.T) {
		_, err := loadProceduresConfig(t, "procedures:\n  postgres:\n    dsn: postgres://inline/db\n    migrateDsnFile: "+writeDSNFile(t, "")+"\n")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "procedures.postgres.migrateDsnFile")
	})

	t.Run("a migrate DSN needs a runtime DSN", func(t *testing.T) {
		t.Setenv(EnvPostgresDSN, "")
		_, err := loadProceduresConfig(t, "procedures:\n  postgres:\n    migrateDsn: postgres://owner/db\n")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "runtime role")
	})
}

func TestObservationIntervals(t *testing.T) {
	cfg, err := loadProceduresConfig(t, "observations:\n  interval: {min: 1m, max: 2h}\n")
	require.NoError(t, err)
	require.Equal(t, time.Minute, cfg.Observations.Interval.Min)
	require.Equal(t, 2*time.Hour, cfg.Observations.Interval.Max)
}

func TestProceduresDryRunTrustedServers(t *testing.T) {
	cfg, err := loadProceduresConfig(t, "procedures:\n  dryRun:\n    trustedServers: [pro, beekeeper, klaus]\n")
	require.NoError(t, err)
	assert.Equal(t, []string{"pro", "beekeeper", "klaus"}, cfg.Procedures.DryRun.TrustedServers)
}
