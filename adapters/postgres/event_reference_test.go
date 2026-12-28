package postgres

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

func TestEventReferenceBindings(t *testing.T) {
	q := EventReference{Schema: "audit"}
	_, _, err := q.statement(0, 20)
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	q.Value = "a_%"
	q.EventType = "T' OR true --"
	q.StreamID = "s-42"
	q.TenantID = true
	q.CustomKeys = []string{"key' || current_user || '"}
	q.QuotedData = true
	_, _, err = q.statement(0, -1)
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	stmt, args, err := q.statement(7, 25)
	require.NoError(t, err)
	require.NoError(t, stmt.validate(Many, OnPool, len(args)))
	require.Equal(t, []any{uint64(7), q.EventType, q.StreamID, q.Value, q.CustomKeys[0], 25}, args)
	for _, arg := range args[1:5] {
		require.NotContains(t, stmt.query.text, arg)
	}
	require.Contains(t, stmt.query.text, "metadata->>'tenantId' = $4")
	require.Contains(t, stmt.query.text, "metadata->'custom'->>($5::text) = $4")
	require.Contains(t, stmt.query.text, "strpos(data::text, to_jsonb($4::text)::text) > 0")
	q.Schema = "public; SELECT 1"
	stmt, args, err = q.statement(7, 25)
	require.NoError(t, err)
	require.ErrorIs(t, stmt.validate(Many, OnPool, len(args)), mink.ErrInvalidQuery)
}

func TestAuditHorizonAcrossEpochs(t *testing.T) {
	db := getTestDBWithCleanup(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var low string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT '4294967299'::xid8::xid::text").Scan(&low))
	require.Equal(t, "3", low)
	err := db.QueryRowContext(ctx, "SELECT '4294967299'::xid8::text::xid::text").Scan(&low)
	require.Equal(t, "22003", pgErrorCode(err))

	// A retained tuple's raw xmin looks like a future XID after half a cycle.
	// Supply that raw value without advancing the cluster's transaction counter.
	var age int64
	var included bool
	require.NoError(t, db.QueryRowContext(ctx, `SELECT age(xmin), `+auditHorizon+`
		FROM (SELECT ((pg_snapshot_xmax(pg_current_snapshot())::text::bigint
			+ 1000000000) % 4294967296)::text::xid AS xmin) historical`).Scan(&age, &included))
	require.Negative(t, age)
	require.True(t, included)

	// In a writing transaction a negative age can also be a real child XID.
	tx := readTestTx(t, ctx, db)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `CREATE TEMP TABLE audit_child (n int);
		SAVEPOINT child; INSERT INTO audit_child VALUES (1)`)
	require.NoError(t, err)
	require.NoError(t, tx.QueryRowContext(ctx, "SELECT age(xmin), "+auditHorizon+" FROM audit_child").Scan(&age, &included))
	require.Negative(t, age)
	require.False(t, included)
}

func TestEventReferenceMatchesAndRedaction(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	db := getTestDBWithCleanup(t)
	db.SetMaxOpenConns(2)
	s := createReadModelTestSchema(t, db)
	store := newTestAdapter(t, db, WithSchema(s))
	require.NoError(t, store.Initialize(ctx))
	table := quoteIdentifier(s) + ".events"
	_, err := db.ExecContext(ctx, "INSERT INTO "+table+`(stream_id,version,event_type,data,metadata) VALUES
        ('s',1,'T','{"sensitive":1}','{"tenantId":"a_%"}'),
        ('s',2,'T','{"sensitive":2}','{"custom":{"first":"a_%","extra":3}}'),
        ('s',3,'T','{}','{"custom":{"second":"a_%"}}'),
        ('s',4,'T','{"nested":["a_%"]}','{}'),
        ('s',5,'T','{"a_%":true}','{}'),
        ('s',6,'T','{"format":"aXYZ"}','{"custom":{"other":"a_%"}}'),
        ('s',7,'T','{"format":"a_%plus"}','{}'),
        ('s',8,'U','{"format":"a_%"}','{}'),
        ('s',9,'T','{"nested":["\u000b\u200b\"\\_%"]}','{}'),
        ('other',1,'T','{"format":"a_%"}','{}')`)
	require.NoError(t, err)
	ref := EventReference{Schema: strings.ToUpper(s), EventType: "T", StreamID: "s", Value: "a_%", TenantID: true, CustomKeys: []string{"first", "second"}, QuotedData: true}
	read := func() []ReferencedEvent {
		result, err := ref.AuditAfter(ctx, db, 0, 20)
		require.NoError(t, err)
		return result
	}
	// Other test sessions can hold back the snapshot horizon across databases.
	settled := func() []ReferencedEvent {
		t.Helper()
		var matches []ReferencedEvent
		var scanErr error
		require.Eventually(t, func() bool {
			matches, scanErr = ref.AuditAfter(ctx, db, 0, 20)
			return scanErr != nil || len(matches) >= 5
		}, 10*time.Second, 10*time.Millisecond)
		require.NoError(t, scanErr)
		require.Len(t, matches, 5)
		return matches
	}
	original := settled()
	for i, ev := range original {
		require.Equal(t, int64(i+1), ev.Version)
	}
	require.JSONEq(t, `{"custom":{"first":"a_%","extra":3}}`, string(original[1].Metadata))
	literal := EventReference{Schema: s, Value: "\v\u200b\"\\_%", QuotedData: true}
	unusual, err := literal.AuditAfter(ctx, db, 0, 20)
	require.NoError(t, err)
	require.Len(t, unusual, 1)
	require.Equal(t, int64(9), unusual[0].Version)
	page, err := ref.AuditAfter(ctx, db, original[0].GlobalPosition, 2)
	require.NoError(t, err)
	require.Equal(t, original[1:3], page)
	rows, err := ref.AuditAfter(ctx, db, 0, 0)
	require.NoError(t, err)
	require.Empty(t, rows)

	tx := readTestTx(t, ctx, db)
	_, err = tx.ExecContext(ctx, "CREATE TABLE "+quoteIdentifier(s)+".marker(id int)")
	require.NoError(t, err)
	for _, version := range []int64{1, 2} {
		n, err := RedactEventData(ctx, tx, quoteIdentifier(s), "s", version, []byte("{}"))
		require.NoError(t, err)
		require.Equal(t, int64(1), n)
	}
	require.Equal(t, original, read(), "uncommitted redactions leaked")
	_, err = RedactEventData(ctx, tx, s, "s", 3, []byte("malformed"))
	require.Equal(t, "22P02", pgErrorCode(err))
	require.NoError(t, tx.Rollback())
	require.Equal(t, original, read())
	var missing bool
	require.NoError(t, db.QueryRowContext(ctx, "SELECT to_regclass($1) IS NULL", s+".marker").Scan(&missing))
	require.True(t, missing)
	n, err := RedactEventData(ctx, db, s, "s", 999, []byte("{}"))
	require.NoError(t, err)
	require.Zero(t, n)

	// Keep an older transaction open while a separate connection rewrites
	// the lowest position. Only that row falls behind the row-age cutoff.
	blocker := readTestTx(t, ctx, db)
	_, err = blocker.ExecContext(ctx, "SELECT pg_current_xact_id()")
	require.NoError(t, err)
	n, err = RedactEventData(ctx, db, strings.ToUpper(s), "s", 1, []byte("{}"))
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	require.Equal(t, original[1:], read())
	evidence := StreamEvidence{Schema: s, Prefixes: []string{"s"}}
	visible, err := evidence.PayloadsAfter(ctx, db, 0, []string{"T"}, 1)
	require.NoError(t, err)
	require.Equal(t, []PositionedPayload{{original[0].GlobalPosition, "T", []byte("{}")}}, visible)
	require.NoError(t, blocker.Commit())
	original[0].Data = []byte("{}")
	require.Equal(t, original, settled(), "only event data may change")
	all := ref
	all.StreamID = "other"
	untouched, err := all.AuditAfter(ctx, db, 0, 1)
	require.NoError(t, err)
	require.Len(t, untouched, 1)
	require.JSONEq(t, `{"format":"a_%"}`, string(untouched[0].Data))
}
