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

type lockResult struct{ ID string }

func TestSelectForUpdateValidation(t *testing.T) {
	w, u := selectRepositories(t, nil, "app")
	bound := w.WithTx(new(sql.Tx)).As("w")
	left := LeftJoin(u.As("u"), "w.OwnerID", Condition{})
	for _, tt := range []struct {
		name     string
		from     Relation
		of       []string
		distinct bool
	}{
		{"pool", w.As("w"), []string{"w"}, false},
		{"nil transaction", w.WithTx(nil).As("w"), []string{"w"}, false},
		{"unspecified", bound, nil, false},
		{"unknown", bound, []string{"workspaces"}, false},
		{"duplicate", bound, []string{"w", "w"}, false},
		{"unsafe", bound, []string{"w FOR SHARE"}, false},
		{"optional join", bound, []string{"u"}, false},
		{"distinct", bound, []string{"w"}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := SelectForUpdate[lockResult](t.Context(), SelectQuery{
				From: tt.from, Fields: map[string]string{"ID": "w.ID"}, Joins: []Join{left}, Distinct: tt.distinct,
			}, RowLock{Of: tt.of})
			require.ErrorIs(t, err, mink.ErrInvalidQuery)
		})
	}
}

func readTestTx(t *testing.T, ctx context.Context, db *sql.DB) *sql.Tx {
	t.Helper()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	return tx
}

func awaitBlockedReader(t *testing.T, ctx context.Context, blocker *sql.Tx, readerPID int) {
	t.Helper()
	require.Eventually(t, func() bool {
		var waiting bool
		err := blocker.QueryRowContext(ctx, "SELECT pg_backend_pid() = ANY(pg_blocking_pids($1))", readerPID).Scan(&waiting)
		return err == nil && waiting
	}, 5*time.Second, 5*time.Millisecond)
}

func TestSelectForUpdateLockScopeAndLifetime(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	db := getTestDBWithCleanup(t)
	db.SetMaxOpenConns(2)
	s := createReadModelTestSchema(t, db)
	w, u := selectRepositories(t, db, s)
	owner := "owner"
	require.NoError(t, u.Insert(ctx, &selectUser{UserKey: owner, Active: true}))
	for _, id := range []string{"b", "a"} {
		require.NoError(t, w.Insert(ctx, &selectWorkspace{ID: id, Name: "old", Status: "open", OwnerID: &owner}))
	}
	_, err := db.ExecContext(ctx, fmt.Sprintf(`
		CREATE TABLE %[1]s.audit (id text);
		CREATE FUNCTION %[1]s.track() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN INSERT INTO %[1]s.audit VALUES (NEW.workspace_id); RETURN NEW; END $$;
		CREATE TRIGGER track AFTER UPDATE ON %[1]s.workspaces FOR EACH ROW EXECUTE FUNCTION %[1]s.track()`, quoteIdentifier(s)))
	require.NoError(t, err)
	query := func(tx *sql.Tx) SelectQuery {
		return SelectQuery{
			From: w.WithTx(tx).As("w"), Fields: map[string]string{"ID": "w.ID"},
			Joins: []Join{{Table: u.As("u"), On: "w.OwnerID"}},
			Where: Where("u.Active", mink.FilterOpEq, true), OrderBy: []mink.OrderBy{{Field: "w.ID"}}, Limit: 1,
		}
	}
	lock := RowLock{Of: []string{"w"}}
	first := readTestTx(t, ctx, db)
	result, err := SelectForUpdate[lockResult](ctx, query(first), lock)
	require.NoError(t, err)
	require.Equal(t, []lockResult{{"a"}}, result)
	audit := func(tx *sql.Tx, want int) {
		t.Helper()
		var n int
		require.NoError(t, tx.QueryRowContext(ctx, "SELECT count(*) FROM "+quoteIdentifier(s)+".audit").Scan(&n))
		require.Equal(t, want, n)
	}
	audit(first, 0)

	waiter := readTestTx(t, ctx, db)
	var pid int
	require.NoError(t, waiter.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid))
	waitCtx, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() {
		_, err := SelectForUpdate[lockResult](waitCtx, query(waiter), lock)
		done <- err
	}()
	awaitBlockedReader(t, ctx, first, pid)
	stop()
	require.ErrorIs(t, <-done, context.Canceled)
	_ = waiter.Rollback()

	second := readTestTx(t, ctx, db)
	skip := func(aliases ...string) []lockResult {
		t.Helper()
		result, err := SelectForUpdate[lockResult](ctx, query(second), RowLock{Of: aliases, SkipLocked: true})
		require.NoError(t, err)
		return result
	}
	require.Equal(t, []lockResult{{"a"}}, skip("u"), "owner remains independently lockable")
	require.Equal(t, []lockResult{{"b"}}, skip("w"))
	change := func(tx *sql.Tx, name string) {
		t.Helper()
		ok, err := w.WithTx(tx).UpdateWhere(ctx, "a", mink.Where("Status", mink.FilterOpEq, "open"), mink.Set("Name", name))
		require.NoError(t, err)
		require.True(t, ok)
	}
	change(first, "committed")
	audit(first, 1)
	audit(second, 0)
	require.Equal(t, []lockResult{{"b"}}, skip("w"))
	require.NoError(t, first.Commit())
	require.Equal(t, []lockResult{{"a"}}, skip("w", "u"))
	change(second, "aborted")
	audit(second, 2)
	require.NoError(t, second.Rollback())
	third := readTestTx(t, ctx, db)
	result, err = SelectForUpdate[lockResult](ctx, query(third), RowLock{Of: []string{"w", "u"}, SkipLocked: true})
	require.NoError(t, err)
	require.Equal(t, []lockResult{{"a"}}, result)
	persisted, err := w.WithTx(third).Get(ctx, "a")
	require.NoError(t, err)
	require.Equal(t, "committed", persisted.Name)
	audit(third, 1)
	require.NoError(t, third.Commit())
}
