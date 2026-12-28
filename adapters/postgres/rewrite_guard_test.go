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
