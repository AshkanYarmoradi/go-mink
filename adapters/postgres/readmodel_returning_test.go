package postgres

import (
	"database/sql"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
	"go-mink.dev/testing/readmodeltest"
)

func TestPostgresRepository_ComputedUpdates(t *testing.T) {
	db := getTestDBWithCleanup(t)
	repo, err := NewPostgresRepository[readmodeltest.Order](db, WithReadModelSchema(createReadModelTestSchema(t, db)))
	require.NoError(t, err)
	readmodeltest.AssertComputedUpdates(t, repo)
	ctx := t.Context()
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	got, err := repo.WithTx(tx).UpdateReturning(ctx, "a", mink.Where("ItemCount", mink.FilterOpEq, 8), mink.Increment("ItemCount", -3))
	require.NoError(t, err)
	require.Equal(t, 5, got.ItemCount)
	require.NoError(t, tx.Rollback())
	got, err = repo.Get(ctx, "a")
	require.NoError(t, err)
	require.Equal(t, 8, got.ItemCount)
	_, err = repo.UpdateReturning(ctx, "b", mink.Where("Version", mink.FilterOpEq, int64(math.MaxInt64)), mink.Increment("Version", 1))
	require.Equal(t, "22003", pgErrorCode(err))
}

type dayCounter struct {
	Day      time.Time `mink:"day,pk,type=date"`
	KeyHash  string    `mink:"key_hash,pk"`
	Count    int32     `mink:"n"`
	Label    string
	External *string `mink:"external,nullable"`
}

func counterRepo(t *testing.T) *PostgresRepository[dayCounter] {
	t.Helper()
	db := getTestDBWithCleanup(t)
	schema := createReadModelTestSchema(t, db)
	_, err := db.ExecContext(t.Context(), "CREATE TABLE "+quoteQualifiedTable(schema, "counters")+` (
		day date NOT NULL, key_hash text NOT NULL, n integer NOT NULL CHECK(n > 0),
		label text NOT NULL DEFAULT 'default label', external text UNIQUE, PRIMARY KEY(day, key_hash))`)
	require.NoError(t, err)
	repo, err := NewPostgresRepository[dayCounter](db, WithReadModelSchema(schema), WithTableName("counters"), WithAutoMigrate(false))
	require.NoError(t, err)
	return repo
}

func bump(day time.Time, key string) mink.UpsertPatch {
	return mink.UpsertPatch{
		Conflict: []string{"Day", "key_hash"},
		Insert:   []mink.Assignment{mink.Set("Day", day), mink.Set("KeyHash", key), mink.Set("n", 1)},
		Update:   []mink.Assignment{mink.Increment("Count", 1)},
	}
}

func TestComputedUpsertConcurrentFirstUse(t *testing.T) {
	repo := counterRepo(t)
	ctx := t.Context()
	day := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	patch := bump(day, "k'1")
	const workers = 12
	type result struct {
		row *dayCounter
		err error
	}
	start := make(chan struct{})
	done := make(chan result, workers)
	// Begin every transaction before opening the barrier. Each replica has a
	// distinct physical session and no row has yet been inserted.
	txs := make([]*sql.Tx, workers)
	for i := range txs {
		tx, err := repo.db.BeginTx(ctx, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = tx.Rollback() })
		txs[i] = tx
	}
	for _, tx := range txs {
		go func() {
			<-start
			row, err := repo.WithTx(tx).UpsertReturning(ctx, patch)
			if err == nil {
				err = tx.Commit()
			} else {
				_ = tx.Rollback()
			}
			done <- result{row, err}
		}()
	}
	close(start)
	counts := make([]int, workers)
	for i := range counts {
		res := <-done
		require.NoError(t, res.err)
		require.NotNil(t, res.row)
		require.Equal(t, "default label", res.row.Label)
		counts[i] = int(res.row.Count)
	}
	slices.Sort(counts)
	for i, n := range counts {
		require.Equal(t, i+1, n)
	}
	for _, other := range []mink.UpsertPatch{bump(day, "k2"), bump(day.AddDate(0, 0, 1), "k'1")} {
		row, err := repo.UpsertReturning(ctx, other)
		require.NoError(t, err)
		require.Equal(t, int32(1), row.Count)
	}
	var persisted int
	err := repo.db.QueryRowContext(ctx, "SELECT n FROM "+quoteQualifiedTable(repo.config.schema, "counters")+" WHERE day=$1 AND key_hash=$2", day, "k'1").Scan(&persisted)
	require.NoError(t, err)
	require.Equal(t, workers, persisted)
}

func TestComputedUpsertConflictsAndRollback(t *testing.T) {
	repo := counterRepo(t)
	ctx := t.Context()
	day := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	first := bump(day, "a")
	first.Insert = append(first.Insert, mink.Set("External", "unique"), mink.Set("Label", "keep"))
	row, err := repo.UpsertReturning(ctx, first)
	require.NoError(t, err)
	require.Equal(t, int32(1), row.Count)
	tx, err := repo.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	row, err = repo.WithTx(tx).UpsertReturning(ctx, bump(day, "a"))
	require.NoError(t, err)
	require.Equal(t, int32(2), row.Count)
	require.NoError(t, tx.Rollback())
	stale := bump(day, "a")
	stale.Guard = new(mink.Where("n", mink.FilterOpEq, 2))
	row, err = repo.UpsertReturning(ctx, stale)
	require.NoError(t, err)
	require.Nil(t, row)
	rejected := bump(day, "a")
	rejected.Update = []mink.Assignment{mink.Increment("Count", -1), mink.Set("Label", "lost")}
	_, err = repo.UpsertReturning(ctx, rejected)
	require.Equal(t, "23514", pgErrorCode(err))
	duplicate := bump(day, "other")
	duplicate.Insert = append(duplicate.Insert, mink.Set("External", "unique"))
	_, err = repo.UpsertReturning(ctx, duplicate)
	require.Equal(t, "23505", pgErrorCode(err))
	row, err = repo.UpsertReturning(ctx, bump(day, "a"))
	require.NoError(t, err)
	require.Equal(t, int32(2), row.Count)
	require.Equal(t, "keep", row.Label)
	require.Equal(t, "unique", *row.External)
}

func TestComputedUpsertValidation(t *testing.T) {
	repo, err := NewPostgresRepository[dayCounter](nil, WithAutoMigrate(false))
	require.NoError(t, err)
	for _, change := range []func(*mink.UpsertPatch){
		func(p *mink.UpsertPatch) { p.Conflict = nil },
		func(p *mink.UpsertPatch) { p.Conflict[1] = "day" },
		func(p *mink.UpsertPatch) { p.Conflict[1] = "unknown" },
		func(p *mink.UpsertPatch) { p.Insert = p.Insert[:1] },
		func(p *mink.UpsertPatch) { p.Insert[2] = mink.Increment("n", 1) },
		func(p *mink.UpsertPatch) { p.Insert[2] = mink.SetIfNull("n", 1) },
		func(p *mink.UpsertPatch) { p.Update[0] = mink.Set("Day", time.Time{}) },
		func(p *mink.UpsertPatch) { p.Update[0] = mink.Maximum("n", math.MaxInt32+1) },
		func(p *mink.UpsertPatch) { p.Guard = new(mink.Where("absent", mink.FilterOpEq, "")) },
	} {
		p := bump(time.Time{}, "a")
		change(&p)
		_, err := repo.UpsertReturning(t.Context(), p)
		require.ErrorIs(t, err, mink.ErrInvalidQuery)
	}
}

func TestComputedIntegerMappings(t *testing.T) {
	type measure struct {
		ID     string
		Small  int16 `mink:"small,type=int2"`
		Approx int64 `mink:"approx,type=double precision"`
		Narrow int64 `mink:"narrow,type=integer"`
	}
	repo, err := NewPostgresRepository[measure](nil, WithAutoMigrate(false))
	require.NoError(t, err)
	guard := mink.Where("ID", mink.FilterOpEq, "a")
	require.NoError(t, repo.ValidateUpdate(guard, mink.Maximum("Small", math.MaxInt16)))
	for _, field := range []string{"Approx", "Narrow"} {
		change := mink.Increment(field, 1)
		require.ErrorIs(t, repo.ValidateUpdate(guard, change), mink.ErrInvalidQuery)
		_, _, err := repo.buildUpdate(nil, guard, []mink.Assignment{change})
		require.ErrorIs(t, err, mink.ErrInvalidQuery)
		_, err = repo.validateUpsert(mink.UpsertPatch{
			Conflict: []string{"ID"},
			Insert:   []mink.Assignment{mink.Set("ID", "a"), mink.Set(field, 1)},
			Update:   []mink.Assignment{change},
		})
		require.ErrorIs(t, err, mink.ErrInvalidQuery)
	}
}
