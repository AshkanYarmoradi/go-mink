package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

func TestInsertProjectionSecondsValidation(t *testing.T) {
	type row struct {
		ID string `mink:"id,pk"`
		At time.Time
	}
	from := configuredModel[row](t, nil, "public", "starts")
	to := configuredModel[row](t, nil, "public", "ends")
	plan := InsertPlan{From: from.As("s"), Key: "a", Rows: [][]mink.Assignment{{mink.Set("ID", Column("s.ID").AddSeconds(time.Second))}}}
	_, err := to.InsertRows(t.Context(), plan)
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	plan.Rows[0] = []mink.Assignment{mink.Set("ID", "target"), mink.Set("At", Column("s.At").AddSeconds(501*time.Nanosecond))}
	query, args, err := to.buildInsertRows(to.db, plan)
	require.NoError(t, err)
	require.Contains(t, query, "pg_catalog.make_interval(secs => $2::pg_catalog.float8)")
	require.Equal(t, []any{"a", float64(501e-9), "target"}, args)
}
func TestInsertProjectionElapsedSeconds(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	db := getTestDBWithCleanup(t)
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	schema := quoteIdentifier(newTestSchema())
	_, err = tx.ExecContext(ctx, "CREATE SCHEMA "+schema+"; SET LOCAL search_path TO "+schema+`;
		SET LOCAL TIME ZONE 'Europe/Amsterdam';
		CREATE TABLE starts(id text PRIMARY KEY, at timestamptz NOT NULL);
		INSERT INTO starts VALUES ('a','2026-03-28 12:00:00')`)
	require.NoError(t, err)
	require.NoError(t, CreateTables(ctx, tx, TableDefinition{Name: "ends", PrimaryKey: []string{"id"}, Columns: []ColumnDefinition{
		{Name: "id", Type: TextType}, {Name: "at", Type: TimestampTZType},
	}}))
	type stamp struct {
		ID string `mink:"id,pk"`
		At time.Time
	}
	open := func(table string) *TxRepository[stamp] {
		rows, err := NewPostgresRepository[stamp](db, WithSchemaSpelling(""), WithTableName(table), WithAutoMigrate(false))
		require.NoError(t, err)
		return rows.WithTx(tx)
	}
	starts, ends := open("starts"), open("ends")
	for _, d := range []time.Duration{499, 500, 501, -501, 1500, 24 * time.Hour, 72*time.Hour + 501} {
		column := Column("s.At")
		plan := InsertPlan{From: starts.As("s"), Key: "a", Rows: [][]mink.Assignment{{mink.Set("ID", d.String()), mink.Set("At", column.AddSeconds(d))}}}
		row, err := ends.InsertOneReturning(ctx, plan)
		require.NoError(t, err)
		require.NotNil(t, row)
		var want time.Time
		require.NoError(t, tx.QueryRowContext(ctx, "SELECT at + make_interval(secs=>$1) FROM starts", d.Seconds()).Scan(&want))
		require.True(t, want.Equal(row.At), "%s: want %v, got %v", d, want, row.At)
		if d%time.Microsecond != 0 {
			plan.Rows[0][1] = mink.Set("At", column.Add(d))
			_, err = ends.InsertRows(ctx, plan)
			require.ErrorIs(t, err, mink.ErrInvalidQuery)
		}
	}
}
