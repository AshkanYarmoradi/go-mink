package postgres

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

func TestStreamEvidenceValidation(t *testing.T) {
	ctx := t.Context()
	q := StreamEvidence{Schema: "events"}
	_, err := q.TypeCounts(ctx, nil)
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	q.Prefixes = []string{"a_%' OR true --", "a"}
	_, err = q.PayloadsAfter(ctx, nil, 0, nil, 1)
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	_, err = q.PayloadsAfter(ctx, nil, 0, []string{"E"}, -1)
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	for _, grouped := range []bool{false, true} {
		args := parameters{"first"}
		source, err := q.source(&args, grouped)
		require.NoError(t, err)
		query, err := source.SQL()
		require.NoError(t, err)
		require.Equal(t, parameters{"first", q.Prefixes[0], "a"}, args)
		require.NotContains(t, query, q.Prefixes[0])
		require.Contains(t, query, "$2::text")
		require.Contains(t, query, "$3::text")
		require.Contains(t, query, "starts_with(")
	}
}

func TestStreamEvidenceOverlappingPrefixes(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	db := getTestDBWithCleanup(t)
	schema := createReadModelTestSchema(t, db)
	table := quoteIdentifier(schema) + ".events"
	_, err := db.ExecContext(ctx, "CREATE TABLE "+table+` (
        global_position bigserial PRIMARY KEY, stream_id text, event_type text, data jsonb DEFAULT '{}',
        metadata jsonb, "timestamp" timestamptz DEFAULT '2025-01-03Z');
        INSERT INTO `+table+`(stream_id,event_type,metadata) VALUES
        ('租_%a-1','E','{}'),
        ('租_%a-1','E','{"custom":{"build":null}}'),
        ('租_%a-1','F','{"custom":{"build":""}}'),
        ('租_%b-2','E','{"custom":{"build":123}}'),
        ('租_%b-3','E','{"custom":{"build":" "}}'),
        ('租_%b-4','E','{}'),
        ('租XXa-1','E','{}'),
        ('租_%A-1','G',NULL);
        INSERT INTO `+table+`(stream_id,event_type,metadata,"timestamp") VALUES
        ('租_%b-old','F','{"custom":{"build":"1"}}','2025-01-02Z')`)
	require.NoError(t, err)
	q := StreamEvidence{Schema: schema, Prefixes: []string{"租_%", "租_%a-", "other"}}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	counts, err := q.TypeCounts(ctx, tx)
	require.NoError(t, err)
	require.Equal(t, []PrefixTypeCount{
		{"租_%", "E", 5}, {"租_%", "F", 2}, {"租_%", "G", 1}, {"租_%a-", "E", 2}, {"租_%a-", "F", 1},
	}, counts)
	require.NoError(t, tx.Rollback())
	missing, err := q.MissingCustomAfter(ctx, db, 1, "build")
	require.NoError(t, err)
	require.Equal(t, map[string]int{"租_%": 4, "租_%a-": 2}, missing)
	page, err := q.PayloadsAfter(ctx, db, 1, []string{"E", "F", "E"}, 2)
	require.NoError(t, err)
	require.Equal(t, []PositionedPayload{{2, "E", []byte("{}")}, {3, "F", []byte("{}")}}, page)
	page, err = q.PayloadsAfter(ctx, db, page[1].GlobalPosition, []string{"E", "' OR true --"}, 10)
	require.NoError(t, err)
	require.Equal(t, []PositionedPayload{{4, "E", []byte("{}")}, {5, "E", []byte("{}")}, {6, "E", []byte("{}")}}, page)
	page, err = q.PayloadsAfter(ctx, db, 0, []string{"E"}, 0)
	require.NoError(t, err)
	require.Empty(t, page)
	ids, err := q.StreamsSince(ctx, db, time.Date(2025, 1, 3, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"租_%a-1", "租_%b-2", "租_%b-3", "租_%b-4", "租_%A-1"}, ids)
	cancel()
	_, err = q.TypeCounts(ctx, db)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, db.Stats().InUse)
}
