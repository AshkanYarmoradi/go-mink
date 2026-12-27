package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
	"go-mink.dev/adapters"
)

func TestEvidenceQueryValidation(t *testing.T) {
	value := "needle"
	for _, q := range []EvidenceQuery{
		{},
		{EventTypes: []string{"E"}, Field: "key"},
		{EventTypes: []string{"E"}, Equal: &value},
		{EventTypes: []string{"E"}, Limit: -1},
		{Field: "key", Equal: &value, Prefixes: []string{"n"}},
		{Prefixes: []string{"n"}},
	} {
		q.Schema = "app"
		_, _, err := q.statement("events.payloads")
		require.ErrorIs(t, err, mink.ErrInvalidQuery)
	}
	q := EvidenceQuery{Schema: "app", EventTypes: []string{"E"}}
	_, _, err := q.statement("events.latest")
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	q.EventTypes = []string{"E') OR true --"}
	q.Field = "key' || current_user || '"
	q.Equal = &value
	stmt, args, err := q.statement("events.payloads")
	require.NoError(t, err)
	require.Equal(t, []any{q.EventTypes[0], q.Field, value}, args)
	for _, arg := range args {
		require.NotContains(t, stmt.query.text, arg)
	}
	q.Schema = "app; SELECT 1"
	stmt, args, err = q.statement("events.payloads")
	require.NoError(t, err)
	require.ErrorIs(t, stmt.validate(Many, OnPool, len(args)), mink.ErrInvalidQuery)
}

func TestEvidenceQueryVisibleRowsAndGaplessFeed(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	db := getTestDBWithCleanup(t)
	db.SetMaxOpenConns(2)
	s := createReadModelTestSchema(t, db)
	store := newTestAdapter(t, db, WithSchema(s))
	require.NoError(t, store.Initialize(ctx))
	base, err := store.Append(ctx, "low", []adapters.EventRecord{{Type: "Created", Data: []byte(`{}`)}}, mink.NoStream)
	require.NoError(t, err)
	cursor := base[0].GlobalPosition
	tx := readTestTx(t, ctx, db)
	_, err = tx.ExecContext(ctx, "INSERT INTO "+quoteIdentifier(s)+`.events
		(stream_id, version, event_type, data, metadata) VALUES ('low', 2, 'Posted', '{}', '{}')`)
	require.NoError(t, err)
	_, err = store.Append(ctx, "high", []adapters.EventRecord{{Type: "Posted", Data: []byte(`{}`)}}, mink.NoStream)
	require.NoError(t, err)
	q := EvidenceQuery{Schema: s, EventTypes: []string{"Posted"}}
	visible, err := q.Payloads(ctx, db)
	require.NoError(t, err)
	require.Equal(t, []EventPayload{{"high", []byte(`{}`)}}, visible)
	own, err := q.Payloads(ctx, tx)
	require.NoError(t, err)
	require.Equal(t, []EventPayload{{"low", []byte(`{}`)}, {"high", []byte(`{}`)}}, own)
	feed, err := store.LoadFromPosition(ctx, cursor, 10)
	require.NoError(t, err)
	require.Empty(t, feed)
	require.NoError(t, tx.Commit())
	feed, err = store.LoadFromPosition(ctx, cursor, 10)
	require.NoError(t, err)
	require.Len(t, feed, 2)
	require.Equal(t, "low", feed[0].StreamID)
	require.Equal(t, "high", feed[1].StreamID)
}

func TestEvidenceQueryPayloadTextAndOrdering(t *testing.T) {
	db := getTestDBWithCleanup(t)
	s := createReadModelTestSchema(t, db)
	ctx := t.Context()
	_, err := db.ExecContext(ctx, "CREATE TABLE "+quoteIdentifier(s)+`.events (
		global_position bigserial, stream_id text, event_type text, data jsonb, "timestamp" timestamptz);
		INSERT INTO `+quoteIdentifier(s)+`.events(stream_id,event_type,data,"timestamp") VALUES
		('z','A','{"key":"租_%x"}', '2025-03-03Z'),
		('a','B','{"key":"租_%x"}', '2025-03-02Z'),
		('z','A','{"key":"租_%x"}', '2025-03-01Z'),
		('b','A','{"key":"租AB"}', '2025-03-04Z'),
		('b','A','{"key":"prefix"}', '2025-03-04Z'),
		('c','C','{"key":"租_%x"}', '2025-03-04Z'),
		('d','A','{"key":null}', '2025-03-04Z'),
		('e','A','{}', '2025-03-04Z'),
		('f','A','{"key":123}', '2025-03-04Z'),
		('g','A','{"key":["租_%x"]}', '2025-03-04Z')`)
	require.NoError(t, err)
	text := "租_%x"
	q := EvidenceQuery{Schema: strings.ToUpper(s), EventTypes: []string{"A", "B"}, Field: "key", Equal: &text}
	ids, err := q.Streams(ctx, db)
	require.NoError(t, err)
	require.Equal(t, []string{"a", "z"}, ids)
	q.Limit = 1
	ids, err = q.Streams(ctx, db)
	require.NoError(t, err)
	require.Equal(t, []string{"a"}, ids)
	q.Limit = 2
	payloads, err := q.Payloads(ctx, db)
	require.NoError(t, err)
	require.Len(t, payloads, 2)
	require.Equal(t, "z", payloads[0].StreamID)
	require.JSONEq(t, `{"key":"租_%x"}`, string(payloads[0].Data))
	require.Equal(t, "a", payloads[1].StreamID)
	q.Limit = 0
	day := func(d int) time.Time { return time.Date(2025, 3, d, 0, 0, 0, 0, time.UTC) }
	since := day(3)
	q.Since = &since
	payloads, err = q.Payloads(ctx, db)
	require.NoError(t, err)
	require.Len(t, payloads, 1)
	require.Equal(t, "z", payloads[0].StreamID)
	q.Since = nil
	number := "123"
	q.Equal = &number
	ids, err = q.Streams(ctx, db)
	require.NoError(t, err)
	require.Equal(t, []string{"f"}, ids, "->> compares the textual form of numbers")
	q.Schema = quoteIdentifier(s)
	q.Equal = nil
	q.Prefixes = []string{"租_%", "pre", "prefix"}
	latest, err := q.Latest(ctx, db)
	require.NoError(t, err)
	require.Equal(t, []FieldEvidence{{"prefix", "b", day(4)}, {text, "a", day(2)}, {text, "z", day(3)}}, latest)
	q.EventTypes = nil
	q.Prefixes = []string{"租_%"}
	latest, err = q.Latest(ctx, db)
	require.NoError(t, err)
	require.Equal(t, []FieldEvidence{{text, "a", day(2)}, {text, "c", day(4)}, {text, "z", day(3)}}, latest)
}

func TestEvidenceQueryCancellationAndLocalTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	db := getTestDBWithCleanup(t)
	s := createReadModelTestSchema(t, db)
	q := EvidenceQuery{Schema: s, EventTypes: []string{"A"}}
	canceled, stop := context.WithCancel(ctx)
	stop()
	_, err := q.Streams(canceled, db)
	require.ErrorIs(t, err, context.Canceled)
	_, err = db.ExecContext(ctx, "CREATE TABLE "+quoteIdentifier(s)+".events (stream_id text, event_type text)")
	require.NoError(t, err)
	blocker := readTestTx(t, ctx, db)
	_, err = blocker.ExecContext(ctx, "LOCK TABLE "+quoteIdentifier(s)+".events IN ACCESS EXCLUSIVE MODE")
	require.NoError(t, err)
	reader := readTestTx(t, ctx, db)
	_, err = reader.ExecContext(ctx, "SET LOCAL statement_timeout = '100ms'")
	require.NoError(t, err)
	_, err = q.Streams(ctx, reader)
	require.Equal(t, "57014", pgErrorCode(err))
	require.False(t, errors.Is(err, context.DeadlineExceeded))
	require.NoError(t, reader.Rollback())
	require.NoError(t, blocker.Rollback())
	ids, err := q.Streams(ctx, db)
	require.NoError(t, err)
	require.Nil(t, ids)
}

func TestEvidenceQueryExactWorkspaceScope(t *testing.T) {
	ctx := t.Context()
	db := getTestDBWithCleanup(t)
	s := createReadModelTestSchema(t, db)
	_, err := db.ExecContext(ctx, "CREATE TABLE "+quoteIdentifier(s)+`.events (
		global_position bigserial, stream_id text, event_type text, data jsonb);
		INSERT INTO `+quoteIdentifier(s)+`.events(stream_id,event_type,data) VALUES
		('shared','Posted','{"workspace":"acme","id":1}'),
		('shared','Posted','{"workspace":"acme-beta","id":2}'),
		('sibling','Posted','{"nested":{"workspace":"acme"}}'),
		('sibling','Posted','{"workspace":["acme"]}'),
		('sibling','Posted','{"workspace":null}'),
		('sibling','Posted','{"workspace":123}'),
		('sibling','Posted','{"comment":"acme"}'),
		('sibling','Draft','{"workspace":"acme"}')`)
	require.NoError(t, err)
	target := "acme"
	q := EvidenceQuery{Schema: s, EventTypes: []string{"Posted"}, Field: "workspace", Equal: &target}
	rows, err := q.Payloads(ctx, db)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "shared", rows[0].StreamID)
	require.JSONEq(t, `{"workspace":"acme","id":1}`, string(rows[0].Data))
	ids, err := q.Streams(ctx, db)
	require.NoError(t, err)
	require.Equal(t, []string{"shared"}, ids)
}
