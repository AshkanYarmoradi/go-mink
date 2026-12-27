package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

func TestAdvisoryLockValidation(t *testing.T) {
	ctx := t.Context()
	require.ErrorIs(t, AdvisoryLockTx(ctx, nil, BigIntKey(1)), mink.ErrInvalidQuery)
	_, err := TryAdvisoryLockTx(ctx, nil, BigIntKey(1))
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	_, err = TrySessionLock(ctx, nil, 1)
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	_, _, err = AdvisoryKey{}.expression()
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	require.ErrorIs(t, CheckReady(ctx, nil), mink.ErrInvalidQuery)
	_, err = ReadDatabaseTime(ctx, nil)
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
}

func TestAdvisoryLockTxKeys(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	a, b := getTestDBWithCleanup(t), getTestDBWithCleanup(t)
	name := fmt.Sprintf("job-'-%d", time.Now().UnixNano())
	var key32, key64 int64
	require.NoError(t, a.QueryRowContext(ctx, "SELECT hashtext($1),hashtextextended($1, 42)", name).Scan(&key32, &key64))
	for _, tc := range []struct {
		label string
		key   AdvisoryKey
		want  int64
	}{
		{"hashtext", HashText(name), key32},
		{"hashtextextended", HashTextExtended(name, 42), key64},
		{"bigint", BigIntKey(-key32), -key32},
	} {
		t.Run(tc.label, func(t *testing.T) {
			owner := beginLockTestTx(t, ctx, a)
			require.NoError(t, AdvisoryLockTx(ctx, owner, tc.key))
			contender := beginLockTestTx(t, ctx, b)
			ok, err := TryAdvisoryLockTx(ctx, contender, BigIntKey(tc.want))
			require.NoError(t, err)
			require.False(t, ok)
			ok, err = TryAdvisoryLockTx(ctx, contender, BigIntKey(tc.want+1))
			require.NoError(t, err)
			require.True(t, ok)
			require.NoError(t, owner.Commit())
			ok, err = TryAdvisoryLockTx(ctx, contender, tc.key)
			require.NoError(t, err)
			require.True(t, ok)
			require.NoError(t, contender.Rollback())
			owner = beginLockTestTx(t, ctx, a)
			ok, err = TryAdvisoryLockTx(ctx, owner, tc.key)
			require.NoError(t, err)
			require.True(t, ok)
		})
	}
}

func beginLockTestTx(t *testing.T, ctx context.Context, db *sql.DB) *sql.Tx {
	t.Helper()
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	return tx
}

func TestAdvisoryLockTxWait(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	a, b := getTestDBWithCleanup(t), getTestDBWithCleanup(t)
	key := BigIntKey(time.Now().UnixNano())
	for _, abort := range []bool{false, true} {
		owner := beginLockTestTx(t, ctx, a)
		waiter := beginLockTestTx(t, ctx, b)
		require.NoError(t, AdvisoryLockTx(ctx, owner, key))
		var pid int
		require.NoError(t, waiter.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid))
		wait, stop := context.WithCancel(ctx)
		defer stop()
		done := make(chan error, 1)
		go func() { done <- AdvisoryLockTx(wait, waiter, key) }()
		// Synchronize on the server reporting this exact owner as blocker.
		require.Eventually(t, func() bool {
			var blocked bool
			err := owner.QueryRowContext(ctx, "SELECT pg_backend_pid()=ANY(pg_blocking_pids($1))", pid).Scan(&blocked)
			return err == nil && blocked
		}, 5*time.Second, 10*time.Millisecond)
		if abort {
			stop()
			require.ErrorIs(t, <-done, context.Canceled)
			require.NoError(t, owner.Rollback())
			_ = waiter.Rollback()
		} else {
			require.NoError(t, owner.Rollback())
			require.NoError(t, <-done)
			require.NoError(t, waiter.Commit())
		}
	}
}

func TestSessionLockCleanup(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	a, b := getTestDBWithCleanup(t), getTestDBWithCleanup(t)
	a.SetMaxOpenConns(1)
	key := time.Now().UnixNano()
	for _, failed := range []bool{false, true} {
		var before, after int
		require.NoError(t, a.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&before))
		attempt, stop := context.WithCancel(ctx)
		lock, err := TrySessionLock(attempt, a, key)
		stop()
		require.NoError(t, err)
		require.NotNil(t, lock)
		defer func() { _ = lock.Unlock(ctx) }()
		require.Equal(t, 1, a.Stats().InUse)
		other, err := TrySessionLock(ctx, b, key)
		require.NoError(t, err)
		require.Nil(t, other)
		require.Zero(t, b.Stats().InUse)
		if failed {
			require.ErrorIs(t, lock.Unlock(attempt), context.Canceled)
		} else {
			require.NoError(t, lock.Unlock(ctx))
		}
		require.NoError(t, lock.Unlock(ctx))
		require.Zero(t, a.Stats().InUse)
		require.NoError(t, a.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&after))
		if failed {
			require.NotEqual(t, before, after)
		} else {
			require.Equal(t, before, after)
		}
		// A discarded session releases its lock when the server observes EOF.
		tx := beginLockTestTx(t, ctx, b)
		require.NoError(t, AdvisoryLockTx(ctx, tx, BigIntKey(key)))
		require.NoError(t, tx.Rollback())
	}
}

func TestDatabaseProbes(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	db := getTestDBWithCleanup(t)
	db.SetMaxOpenConns(1)
	_, err := db.ExecContext(ctx, "SET search_path = ''; SET TIME ZONE 'America/New_York'")
	require.NoError(t, err)
	require.NoError(t, CheckReady(ctx, db))
	var before, after time.Time
	require.NoError(t, db.QueryRowContext(ctx, "SELECT clock_timestamp()").Scan(&before))
	now, err := ReadDatabaseTime(ctx, db)
	require.NoError(t, err)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT clock_timestamp()").Scan(&after))
	require.Equal(t, time.UTC, now.Location())
	require.False(t, now.Before(before) || now.After(after))
	canceled, stop := context.WithCancel(ctx)
	stop()
	require.ErrorIs(t, CheckReady(canceled, db), context.Canceled)
	require.NoError(t, db.Close())
	require.Error(t, CheckReady(ctx, db))
	now, err = ReadDatabaseTime(ctx, db)
	require.Error(t, err)
	require.Zero(t, now)
}
