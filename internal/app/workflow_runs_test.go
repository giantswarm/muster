package app

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/muster/v5/internal/config"
	"github.com/giantswarm/muster/v5/internal/workflow/runstore"
)

func TestOpenWorkflowRunStoreWithoutADatabaseIsMemory(t *testing.T) {
	store, err := openWorkflowRunStore(context.Background(), config.DatabaseConfig{})
	require.NoError(t, err)
	defer store.Close()
	assert.IsType(t, &runstore.Memory{}, store)
}

func TestOpenWorkflowRunStoreRefusesADSNThatDoesNotParse(t *testing.T) {
	_, err := openWorkflowRunStore(context.Background(), config.DatabaseConfig{DSN: "postgres://h/db", MigrateDSN: "postgres://h:notaport/db"})
	require.ErrorContains(t, err, "postgres.migrateDsn")
}

func TestOpenWorkflowRunStoreGivesUpWhenItsContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := openWorkflowRunStore(ctx, config.DatabaseConfig{DSN: "postgres://muster@127.0.0.1:1/db?connect_timeout=1"})
	require.Error(t, err)
}
