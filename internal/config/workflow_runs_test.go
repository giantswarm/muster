package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func loadWorkflowRunsConfig(t *testing.T, yaml string) (MusterConfig, error) {
	t.Helper()
	dir := t.TempDir()
	if yaml != "" {
		require.NoError(t, os.WriteFile(filepath.Join(dir, configFileName), []byte(yaml), 0o600))
	}
	return LoadConfig(dir)
}

func dsnFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "dsn")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func TestDatabaseDSN(t *testing.T) {
	t.Run("none gives none", func(t *testing.T) {
		t.Setenv(EnvDatabaseDSN, "")
		t.Setenv(EnvDatabaseMigrateDSN, "")
		cfg, err := loadWorkflowRunsConfig(t, "")
		require.NoError(t, err)
		assert.Empty(t, cfg.Postgres.DSN)
		assert.Empty(t, cfg.Postgres.MigrateDSN)
	})

	t.Run("files are read and trimmed", func(t *testing.T) {
		t.Setenv(EnvDatabaseDSN, "")
		t.Setenv(EnvDatabaseMigrateDSN, "")
		runtime, owner := dsnFile(t, "postgres://muster@h/db\n"), dsnFile(t, "postgres://owner@h/db")
		cfg, err := loadWorkflowRunsConfig(t, "postgres:\n  dsnFile: "+runtime+"\n  migrateDsnFile: "+owner+"\n")
		require.NoError(t, err)
		assert.Equal(t, "postgres://muster@h/db", cfg.Postgres.DSN)
		assert.Equal(t, "postgres://owner@h/db", cfg.Postgres.MigrateDSN)
	})

	t.Run("a missing migrate file means none", func(t *testing.T) {
		t.Setenv(EnvDatabaseDSN, "")
		t.Setenv(EnvDatabaseMigrateDSN, "")
		runtime := dsnFile(t, "postgres://muster@h/db")
		cfg, err := loadWorkflowRunsConfig(t, "postgres:\n  dsnFile: "+runtime+"\n  migrateDsnFile: /nonexistent/migrate-dsn\n")
		require.NoError(t, err)
		assert.Empty(t, cfg.Postgres.MigrateDSN)
	})

	t.Run("an empty DSN file is refused", func(t *testing.T) {
		t.Setenv(EnvDatabaseDSN, "")
		_, err := loadWorkflowRunsConfig(t, "postgres:\n  dsnFile: "+dsnFile(t, "\n")+"\n")
		require.ErrorContains(t, err, "postgres.dsnFile")
	})

	t.Run("the environment fills in", func(t *testing.T) {
		t.Setenv(EnvDatabaseDSN, "postgres://env@h/db")
		t.Setenv(EnvDatabaseMigrateDSN, "postgres://envowner@h/db")
		cfg, err := loadWorkflowRunsConfig(t, "")
		require.NoError(t, err)
		assert.Equal(t, "postgres://env@h/db", cfg.Postgres.DSN)
		assert.Equal(t, "postgres://envowner@h/db", cfg.Postgres.MigrateDSN)
	})

	t.Run("a migrate DSN needs a runtime DSN", func(t *testing.T) {
		t.Setenv(EnvDatabaseDSN, "")
		t.Setenv(EnvDatabaseMigrateDSN, "")
		_, err := loadWorkflowRunsConfig(t, "postgres:\n  migrateDsn: postgres://owner@h/db\n")
		require.ErrorContains(t, err, "a migrate DSN needs the DSN of muster's runtime role")
	})
}

func TestWorkflowRunsRetention(t *testing.T) {
	d, err := WorkflowRunsConfig{}.RetentionDuration()
	require.NoError(t, err)
	assert.Equal(t, 30*24*time.Hour, d)

	d, err = WorkflowRunsConfig{Retention: "168h"}.RetentionDuration()
	require.NoError(t, err)
	assert.Equal(t, 7*24*time.Hour, d)

	for _, bad := range []string{"a week", "0s", "-1h"} {
		_, err := WorkflowRunsConfig{Retention: bad}.RetentionDuration()
		assert.Error(t, err, bad)
	}
}
