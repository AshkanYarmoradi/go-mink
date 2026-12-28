package mink_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
	"go-mink.dev/adapters"
	"go-mink.dev/adapters/postgres"
	"go-mink.dev/encryption/local"
)

// Pause the transparent adapter after Load releases its connection and
// before the event store can use the stale payload.
type pausedBackfill struct {
	adapters.EventStoreAdapter
	loaded chan struct{}
	resume chan struct{}
}

func (a *pausedBackfill) UnwrapEventStore() adapters.EventStoreAdapter { return a.EventStoreAdapter }

func (a *pausedBackfill) Load(ctx context.Context, stream string, from int64) ([]adapters.StoredEvent, error) {
	events, err := a.EventStoreAdapter.Load(ctx, stream, from)
	close(a.loaded)
	select {
	case <-a.resume:
		return events, err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestReEncryptStreamInPlace_PostgresConcurrentRedaction(t *testing.T) {
	pg := newE2EPGBase(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	const stream = "account-7"
	original, err := pg.Adapter.Append(ctx, stream, []adapters.EventRecord{
		{Type: "Registered", Data: []byte(`{"name":{"first":"one"},"note":"remove"}`)},
		{Type: "Registered", Data: []byte(`{"name":{"first":"sensitive"}}`)},
	}, adapters.NoStream)
	require.NoError(t, err)
	key := make([]byte, 32)
	_, err = rand.Read(key)
	require.NoError(t, err)
	provider, err := local.New(local.WithKey("k", key))
	require.NoError(t, err)
	t.Cleanup(func() { _ = provider.Close() })
	encryption := mink.WithFieldEncryption(mink.NewFieldEncryptionConfig(
		mink.WithEncryptionProvider(provider), mink.WithDefaultKeyID("k"),
		mink.WithEncryptedFields("Registered", "name.first", "name"),
	))
	adapter := &pausedBackfill{pg.Adapter, make(chan struct{}), make(chan struct{})}
	store := mink.New(adapter, encryption, mink.WithRequiredConditionalRewrites())
	type outcome struct {
		count int
		keys  []string
		err   error
	}
	done := make(chan outcome, 1)
	go func() {
		n, keys, err := store.ReEncryptStreamInPlace(ctx, stream)
		done <- outcome{n, keys, err}
	}()
	select {
	case <-adapter.loaded:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	tx, err := pg.DB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	n, err := postgres.RedactEventData(ctx, tx, pg.Schema, stream, 2, []byte(`{"removed":true}`))
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	require.NoError(t, tx.Commit())
	close(adapter.resume)
	select {
	case result := <-done:
		require.ErrorIs(t, result.err, mink.ErrConcurrencyConflict)
		require.Equal(t, 1, result.count)
		require.Equal(t, []string{"k"}, result.keys)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	fresh := mink.New(pg.Adapter, encryption)
	rewritten, keys, err := fresh.ReEncryptStreamInPlace(ctx, stream)
	require.NoError(t, err)
	require.Zero(t, rewritten)
	require.Empty(t, keys)
	raw, err := fresh.LoadRaw(ctx, stream, 0)
	require.NoError(t, err)
	require.Len(t, raw, 2)
	require.True(t, mink.IsEncrypted(raw[0].Metadata))
	require.False(t, mink.IsEncrypted(raw[1].Metadata))
	require.Equal(t, original[1].ID, raw[1].ID)
	require.JSONEq(t, `{"removed":true}`, string(raw[1].Data))
	n, err = postgres.RedactEventData(ctx, pg.DB, pg.Schema, stream, 1, []byte(`[]`))
	require.ErrorIs(t, err, postgres.ErrEncryptedEventData)
	require.Zero(t, n)
	n, err = postgres.RedactEventData(ctx, pg.DB, pg.Schema, stream, 1, original[0].Data)
	require.ErrorIs(t, err, postgres.ErrEncryptedEventData)
	require.Zero(t, n)
	after, err := fresh.LoadRaw(ctx, stream, 0)
	require.NoError(t, err)
	require.Equal(t, raw, after)
	// The sealed parent hides a second sealed value. Removing a plaintext
	// sibling must leave both levels of the envelope readable.
	var object map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw[0].Data, &object))
	delete(object, "note")
	redacted, err := json.Marshal(object)
	require.NoError(t, err)
	n, err = postgres.RedactEventData(ctx, pg.DB, pg.Schema, stream, 1, redacted)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	after, err = fresh.LoadRaw(ctx, stream, 0)
	require.NoError(t, err)
	require.Equal(t, raw[0].Metadata, after[0].Metadata)
	plain, err := fresh.DecryptStoredEvent(ctx, after[0])
	require.NoError(t, err)
	require.JSONEq(t, `{"name":{"first":"one"}}`, string(plain.Data))
}
