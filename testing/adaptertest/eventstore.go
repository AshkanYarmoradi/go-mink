// Package adaptertest checks observable storage behavior without importing a driver.
package adaptertest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go-mink.dev/adapters"
)

// AssertEventStore runs the core stream contract on an initialized, empty,
// isolated store. The caller owns initialization, teardown and Close.
// The suite writes multiple streams and calls Append concurrently.
func AssertEventStore(t *testing.T, store adapters.EventStoreAdapter) {
	t.Helper()
	t.Run("stream", func(t *testing.T) { checkStream(t, store) })
	t.Run("rejected writes", func(t *testing.T) { checkRejections(t, store) })
	t.Run("concurrent creation", func(t *testing.T) { checkWriters(t, store, adapters.NoStream) })
	t.Run("concurrent update", func(t *testing.T) { checkWriters(t, store, 1) })
}

func records() []adapters.EventRecord {
	return []adapters.EventRecord{
		{Type: "Opened", Data: []byte(`{"n":1}`), Metadata: adapters.Metadata{
			TenantID: "one", UserID: "actor", CorrelationID: "trace", CausationID: "request",
			Custom: map[string]string{"label": "initial"},
		}},
		{Type: "Changed", Data: []byte(`{"n":2}`)},
	}
}

func checkStream(t *testing.T, store adapters.EventStoreAdapter) {
	ctx := t.Context()
	const id = "Ledger-stream"
	position, err := store.GetLastPosition(ctx)
	require.NoError(t, err)
	require.Zero(t, position)
	empty, err := store.Load(ctx, id, 0)
	require.NoError(t, err)
	require.Empty(t, empty)
	_, err = store.GetStreamInfo(ctx, id)
	require.ErrorIs(t, err, adapters.ErrStreamNotFound)

	input := records()
	written, err := store.Append(ctx, id, input, adapters.NoStream)
	require.NoError(t, err)
	require.Len(t, written, 2)
	require.NotEqual(t, written[0].ID, written[1].ID)
	for i, event := range written {
		require.NotEmpty(t, event.ID)
		require.Equal(t, id, event.StreamID)
		require.Equal(t, int64(i+1), event.Version)
		require.Greater(t, event.GlobalPosition, position)
		position = event.GlobalPosition
		require.False(t, event.Timestamp.IsZero())
		require.Equal(t, input[i].Type, event.Type)
		require.JSONEq(t, string(input[i].Data), string(event.Data))
		require.Equal(t, records()[i].Metadata, event.Metadata)
	}

	// Neither input nor returned buffers may allow callers to rewrite history.
	input[0].Data[0] = '!'
	written[0].Metadata.Custom["label"] = "modified"
	all, err := store.Load(ctx, id, 0)
	require.NoError(t, err)
	require.Len(t, all, 2)
	for i, want := range records() {
		require.Equal(t, written[i].ID, all[i].ID)
		require.Equal(t, written[i].GlobalPosition, all[i].GlobalPosition)
		require.Equal(t, written[i].Version, all[i].Version)
		require.Equal(t, id, all[i].StreamID)
		require.Equal(t, want.Type, all[i].Type)
		require.JSONEq(t, string(want.Data), string(all[i].Data))
		require.Equal(t, want.Metadata, all[i].Metadata)
	}
	all[1].Data[0] = '!'
	suffix, err := store.Load(ctx, id, 1)
	require.NoError(t, err)
	require.Len(t, suffix, 1)
	require.Equal(t, all[1].ID, suffix[0].ID)
	require.JSONEq(t, string(records()[1].Data), string(suffix[0].Data))
	info, err := store.GetStreamInfo(ctx, id)
	require.NoError(t, err)
	require.Equal(t, id, info.StreamID)
	require.Equal(t, "Ledger", info.Category)
	require.Equal(t, int64(2), info.Version)
	require.Equal(t, int64(2), info.EventCount)

	next, err := store.Append(ctx, "Other-stream", records()[:1], adapters.AnyVersion)
	require.NoError(t, err)
	require.Len(t, next, 1)
	require.Greater(t, next[0].GlobalPosition, position)
	last, err := store.GetLastPosition(ctx)
	require.NoError(t, err)
	require.Equal(t, next[0].GlobalPosition, last)
}

func checkRejections(t *testing.T, store adapters.EventStoreAdapter) {
	ctx := t.Context()
	const id = "Ledger-guards"
	for _, tc := range []struct {
		id      string
		batch   []adapters.EventRecord
		version int64
		want    error
	}{
		{"", records(), adapters.AnyVersion, adapters.ErrEmptyStreamID},
		{id, nil, adapters.AnyVersion, adapters.ErrNoEvents},
		{id, records(), -3, adapters.ErrInvalidVersion},
		{id, records(), adapters.StreamExists, adapters.ErrStreamNotFound},
		{id, records(), 1, adapters.ErrConcurrencyConflict},
	} {
		_, err := store.Append(ctx, tc.id, tc.batch, tc.version)
		require.ErrorIs(t, err, tc.want)
	}
	_, err := store.Append(ctx, id, records()[:1], adapters.NoStream)
	require.NoError(t, err)
	_, err = store.Append(ctx, id, records()[:1], adapters.StreamExists)
	require.NoError(t, err)
	_, err = store.Append(ctx, id, records(), 1)
	require.ErrorIs(t, err, adapters.ErrConcurrencyConflict)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = store.Append(canceled, id, records(), adapters.AnyVersion)
	require.ErrorIs(t, err, context.Canceled)
	got, err := store.Load(ctx, id, 0)
	require.NoError(t, err)
	require.Len(t, got, 2)
}

func checkWriters(t *testing.T, store adapters.EventStoreAdapter, version int64) {
	ctx := t.Context()
	id := "Race-create"
	if version > 0 {
		id = "Race-update"
		_, err := store.Append(ctx, id, records()[:1], adapters.NoStream)
		require.NoError(t, err)
	}
	ready := make(chan struct{}, 2)
	start := make(chan struct{})
	results := make(chan error, 2)
	for range 2 {
		go func() {
			ready <- struct{}{}
			<-start
			_, err := store.Append(ctx, id, records(), version)
			results <- err
		}()
	}
	<-ready
	<-ready
	close(start)
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	require.NoError(t, first)
	require.ErrorIs(t, second, adapters.ErrConcurrencyConflict)
	got, err := store.Load(ctx, id, version)
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.Equal(t, version+1, got[0].Version)
	require.Equal(t, version+2, got[1].Version)
}
