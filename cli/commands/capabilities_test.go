package commands

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go-mink.dev/adapters"
	"go-mink.dev/adapters/memory"
	"go-mink.dev/cli/config"
)

// A backend for stream inspection need not expose DDL, migrations or projections.
type inspectionOnly struct {
	adapters.EventStoreAdapter
	adapters.StreamQueryAdapter
	closed bool
}

func (s *inspectionOnly) Close() error {
	s.closed = true
	return s.EventStoreAdapter.Close()
}
func TestCommandRequiresOnlyItsCapability(t *testing.T) {
	backend := memory.NewAdapter()
	viewer := &inspectionOnly{EventStoreAdapter: backend, StreamQueryAdapter: backend}
	stream, cleanup, err := openCapability[adapters.StreamQueryAdapter](viewer, nil)
	require.NoError(t, err)
	_, err = stream.ListStreams(t.Context(), "", 10)
	require.NoError(t, err)
	require.False(t, viewer.closed)
	cleanup()
	require.True(t, viewer.closed)
	backend = memory.NewAdapter()
	viewer = &inspectionOnly{EventStoreAdapter: backend, StreamQueryAdapter: backend}
	migration, _, err := openCapability[adapters.MigrationAdapter](viewer, nil)
	require.ErrorContains(t, err, "MigrationAdapter")
	require.Nil(t, migration)
	require.True(t, viewer.closed)
}
func TestOfflineSchemaDialect(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Database.Driver = "unknown"
	ddl, err := generateSchemaFromAdapter(t.Context(), cfg)
	require.ErrorContains(t, err, "unsupported")
	require.Empty(t, ddl)
	cfg.Database.Driver = "postgres"
	cfg.Database.URL = "never-connect"
	ddl, err = generateSchemaFromAdapter(t.Context(), cfg)
	require.NoError(t, err)
	require.Contains(t, ddl, "PostgreSQL")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	ddl, err = generateSchemaFromAdapter(ctx, cfg)
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, ddl)
}
