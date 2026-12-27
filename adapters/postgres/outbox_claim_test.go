package postgres

import (
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"go-mink.dev/adapters"
)

func TestPostgresOutboxClaimReclamation(t *testing.T) {
	first := setupIntegrationTest(t)
	second, err := NewAdapter(os.Getenv("TEST_DATABASE_URL"), WithSchema(first.schema))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, second.Close()) })
	ctx := t.Context()
	a, b := NewOutboxStoreFromAdapter(first), NewOutboxStoreFromAdapter(second)
	require.NoError(t, a.Initialize(ctx))
	schedule := func() {
		t.Helper()
		require.NoError(t, a.Schedule(ctx, []*adapters.OutboxMessage{{
			AggregateID: "Order-1", EventType: "Placed", Destination: "test", Payload: []byte(`{}`),
		}}))
	}
	fetch := func(store *OutboxStore) adapters.OutboxClaim {
		t.Helper()
		msgs, err := store.FetchPending(ctx, 1)
		require.NoError(t, err)
		require.Len(t, msgs, 1)
		return msgs[0].Claim()
	}
	schedule()
	old := fetch(a)
	n, err := b.ReclaimStale(ctx, 0)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	require.ErrorIs(t, a.FailClaim(ctx, old, nil), adapters.ErrOutboxClaimLost)
	current := fetch(b)
	require.Equal(t, old.ID, current.ID)
	require.Equal(t, old.Attempt+1, current.Attempt)
	require.ErrorIs(t, a.FailClaim(ctx, old, nil), adapters.ErrOutboxClaimLost)

	// A stale member cannot prevent completion of an unrelated active claim.
	schedule()
	other := fetch(a)
	require.ErrorIs(t, a.CompleteClaims(ctx, []adapters.OutboxClaim{old, other}), adapters.ErrOutboxClaimLost)
	msg, err := b.get(ctx, other.ID)
	require.NoError(t, err)
	require.Equal(t, adapters.OutboxCompleted, msg.Status)
	require.NoError(t, b.FailClaim(ctx, current, errors.New("delivery failed")))
	n, err = b.MoveToDeadLetter(ctx, 2)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	require.ErrorIs(t, a.CompleteClaims(ctx, []adapters.OutboxClaim{old}), adapters.ErrOutboxClaimLost)
	require.ErrorIs(t, a.FailClaim(ctx, old, nil), adapters.ErrOutboxClaimLost)
	msg, err = a.get(ctx, old.ID)
	require.NoError(t, err)
	require.Equal(t, adapters.OutboxDeadLetter, msg.Status)
	require.Equal(t, "delivery failed", msg.LastError)

	schedule()
	retry := fetch(a)
	require.NoError(t, a.FailClaim(ctx, retry, nil))
	n, err = b.RetryFailed(ctx, 3)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	winner := fetch(b)
	require.Equal(t, retry.Attempt+1, winner.Attempt)
	require.NoError(t, b.CompleteClaims(ctx, []adapters.OutboxClaim{winner}))
	require.ErrorIs(t, a.FailClaim(ctx, retry, errors.New("late failure")), adapters.ErrOutboxClaimLost)
	msg, err = a.get(ctx, retry.ID)
	require.NoError(t, err)
	require.Equal(t, adapters.OutboxCompleted, msg.Status)
}
