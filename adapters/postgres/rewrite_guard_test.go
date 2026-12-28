package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go-mink.dev/adapters"
)

func TestRedactEventDataChecksStoredEnvelope(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	db := getTestDBWithCleanup(t)
	schema := createReadModelTestSchema(t, db)
	adapter := newTestAdapter(t, db, WithSchema(schema))
	require.NoError(t, adapter.Initialize(ctx))
	const stream = "audit-a"
	_, err := adapter.Append(ctx, stream, []adapters.EventRecord{
		{Type: "Plain", Data: []byte(`{}`)},
		{Type: "Protected", Data: []byte(`{"value":"kept","object":{"0":"ciphertext"},"plain":"secret"}`),
			Metadata: adapters.Metadata{Custom: map[string]string{"$encrypted_fields": `["value.hidden","value","object.0"]`}}},
	}, adapters.NoStream)
	require.NoError(t, err)
	original, err := adapter.Load(ctx, stream, 1)
	require.NoError(t, err)
	require.Len(t, original, 1)
	rejected, err := RedactEventDataIfMatch(ctx, db, schema, stream, 2, original[0].Data, []byte(`{}`))
	require.ErrorIs(t, err, ErrEncryptedEventData)
	require.Zero(t, rejected)
	conn, err := db.Conn(ctx)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	for _, value := range []string{
		`"removed"`, `123`, `true`, `[]`, `null`, `{}`,
		`{"value":"changed","object":{"0":"ciphertext"}}`,
		`{"value":"kept","object":{"0":null}}`,
		`{"value":"kept","object":["ciphertext"]}`,
	} {
		n, err := RedactEventData(ctx, conn, schema, stream, 1, []byte(value))
		require.NoError(t, err)
		require.Equal(t, int64(1), n)
		n, err = RedactEventData(ctx, conn, schema, stream, 2, []byte(value))
		require.ErrorIs(t, err, ErrEncryptedEventData)
		require.Zero(t, n)
		actual, err := adapter.Load(ctx, stream, 0)
		require.NoError(t, err)
		require.JSONEq(t, value, string(actual[0].Data))
		require.Equal(t, original[0], actual[1])
	}
	tx := readTestTx(t, ctx, db)
	n, err := RedactEventData(ctx, tx, schema, stream, 2, []byte(`{"value":"kept","object":{"0":"ciphertext"}}`))
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	n, err = RedactEventData(ctx, tx, schema, stream, 2, []byte(`null`))
	require.ErrorIs(t, err, ErrEncryptedEventData)
	require.Zero(t, n)
	require.NoError(t, tx.Rollback())
	actual, err := adapter.Load(ctx, stream, 1)
	require.NoError(t, err)
	require.Equal(t, original, actual)
	n, err = RedactEventData(ctx, conn, schema, stream, 3, []byte(`[]`))
	require.NoError(t, err)
	require.Zero(t, n)
	require.ErrorIs(t, adapter.RewriteEventDataIfMatch(ctx, stream, 3, []byte(`{}`), []byte(`{}`), adapters.Metadata{}), ErrConcurrencyConflict)
}

func TestRedactEventDataIfMatchConcurrentWriters(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	db := getTestDBWithCleanup(t)
	db.SetMaxOpenConns(2)
	schema := createReadModelTestSchema(t, db)
	adapter := newTestAdapter(t, db, WithSchema(schema))
	require.NoError(t, adapter.Initialize(ctx))
	const stream = "profile-1"
	_, err := adapter.Append(ctx, stream, []adapters.EventRecord{
		{Type: "Profile", Data: []byte(`{"phone":"A","name":"B"}`)},
		{Type: "Other", Data: []byte(`null`)},
	}, adapters.NoStream)
	require.NoError(t, err)
	read := func(handle any) []byte {
		t.Helper()
		q := EvidenceQuery{Schema: schema, EventTypes: []string{"Profile"}}
		rows, err := q.Payloads(ctx, handle)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		return rows[0].Data
	}

	first := readTestTx(t, ctx, db)
	second := readTestTx(t, ctx, db)
	var pid int
	require.NoError(t, second.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid))
	observed := read(second)
	require.Equal(t, observed, read(first))
	// Whitespace and key order do not affect JSONB equality.
	n, err := RedactEventDataIfMatch(ctx, first, schema, stream, 1,
		[]byte(`{ "name": "B", "phone": "A" }`), []byte(`{"name":"B"}`))
	require.NoError(t, err)
	require.Equal(t, int64(1), n)

	type result struct {
		n   int64
		err error
	}
	done := make(chan result, 1)
	go func() {
		n, err := RedactEventDataIfMatch(ctx, second, schema, stream, 1, observed, []byte(`{"phone":"A"}`))
		done <- result{n, err}
	}()
	awaitBlockedReader(t, ctx, first, pid)
	require.NoError(t, first.Commit())
	select {
	case stale := <-done:
		require.ErrorIs(t, stale.err, ErrConcurrencyConflict)
		require.Zero(t, stale.n)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	// A conflict leaves the caller's transaction open. Retry from the
	// winning value so the second removal cannot restore the first.
	current := read(second)
	require.JSONEq(t, `{"name":"B"}`, string(current))
	n, err = RedactEventDataIfMatch(ctx, second, schema, stream, 1, current, []byte(`{}`))
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	require.JSONEq(t, `{}`, string(read(second)))
	require.NoError(t, second.Rollback())
	require.Equal(t, current, read(db))
	n, err = RedactEventDataIfMatch(ctx, db, schema, stream, 1, current, []byte(`{}`))
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	require.JSONEq(t, `{}`, string(read(db)))

	n, err = RedactEventDataIfMatch(ctx, db, schema, stream, 99, observed, []byte(`{}`))
	require.ErrorIs(t, err, ErrConcurrencyConflict)
	require.Zero(t, n)
	n, err = RedactEventDataIfMatch(ctx, db, schema, stream, 2, nil, []byte(`{}`))
	require.ErrorIs(t, err, ErrConcurrencyConflict)
	require.Zero(t, n)
	n, err = RedactEventDataIfMatch(ctx, db, schema, stream, 2, []byte(`null`), []byte(`{}`))
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
}
