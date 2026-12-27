package postgres

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go-mink.dev/adapters"
)

func TestPostgresIdempotencyStore_FinalizeReservation(t *testing.T) {
	store := setupIdempotencyTestStore(t)
	ctx := context.Background()
	now := time.Now()
	first := adapters.IdempotencyRecord{
		Key: "retry", CommandType: "Create", Error: adapters.IdempotencyProcessingMarker,
		Response: []byte(`"first"`), ProcessedAt: now, ExpiresAt: now.Add(time.Hour),
	}
	next := first
	next.Response = []byte(`"second"`)
	winner := &adapters.IdempotencyRecord{
		Key: first.Key, CommandType: first.CommandType, Success: true,
		AggregateID: "winner", Version: 2, Response: []byte(`{"ok":true}`),
		ProcessedAt: now, ExpiresAt: now.Add(24 * time.Hour),
	}
	stale := *winner
	stale.AggregateID = "stale"
	checkStale := func() {
		t.Helper()
		for _, result := range []*adapters.IdempotencyRecord{nil, &stale} {
			changed, err := store.FinalizeReservation(ctx, &first, result)
			require.NoError(t, err)
			require.False(t, changed)
		}
	}

	// Advance the stored lease without sleeping. The old handler still holds
	// its original timestamps, so the guard must use the persisted expiry.
	expired := first
	expired.ExpiresAt = now.Add(-time.Hour)
	require.NoError(t, store.Store(ctx, &expired))
	checkStale()
	reserved, err := store.StoreIfAbsent(ctx, &next)
	require.NoError(t, err)
	require.True(t, reserved)
	checkStale()
	applied, err := store.FinalizeReservation(ctx, &next, winner)
	require.NoError(t, err)
	require.True(t, applied)
	checkStale()
	released, err := store.FinalizeReservation(ctx, &next, nil)
	require.NoError(t, err)
	require.False(t, released)
	got, err := store.Get(ctx, next.Key)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.True(t, got.Success)
	assert.Empty(t, got.Error)
	assert.Equal(t, winner.AggregateID, got.AggregateID)
	assert.Equal(t, winner.Version, got.Version)
	assert.JSONEq(t, string(winner.Response), string(got.Response))

	require.NoError(t, store.Delete(ctx, next.Key))
	reserved, err = store.StoreIfAbsent(ctx, &next)
	require.NoError(t, err)
	require.True(t, reserved)
	released, err = store.FinalizeReservation(ctx, &next, nil)
	require.NoError(t, err)
	require.True(t, released)
	checkStale()
	got, err = store.Get(ctx, next.Key)
	require.NoError(t, err)
	assert.Nil(t, got)
}

// TestPostgresIdempotencyStore_StoreIfAbsent_ConcurrentRace verifies that under a
// real concurrent race on the same key, exactly one StoreIfAbsent wins. The DB
// unique constraint — not application timing — is what enforces single execution,
// which is the whole point of the reservation primitive.
func TestPostgresIdempotencyStore_StoreIfAbsent_ConcurrentRace(t *testing.T) {
	store := setupIdempotencyTestStore(t)
	ctx := context.Background()
	key := fmt.Sprintf("race-%d", time.Now().UnixNano())

	const racers = 8
	oks := make([]bool, racers)
	errs := make([]error, racers)

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rec := &adapters.IdempotencyRecord{
				Key:         key,
				CommandType: "RaceCommand",
				Success:     true,
				ProcessedAt: time.Now(),
				ExpiresAt:   time.Now().Add(time.Hour),
			}
			<-start // release all racers together to maximize contention
			oks[i], errs[i] = store.StoreIfAbsent(ctx, rec)
		}(i)
	}
	close(start)
	wg.Wait()

	wins := 0
	for i := range errs {
		require.NoError(t, errs[i])
		if oks[i] {
			wins++
		}
	}
	assert.Equal(t, 1, wins, "exactly one racer may reserve the key")
}
