package postgres

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"go-mink.dev/adapters"
)

func TestFeedRewriteWithPinnedTransaction(t *testing.T) {
	a := setupIntegrationTest(t)
	ctx := t.Context()
	events, err := a.Append(ctx, "order-a", []adapters.EventRecord{
		{Type: "First", Data: []byte(`{}`)},
		{Type: "Second", Data: []byte(`{}`)},
	}, adapters.NoStream)
	require.NoError(t, err)
	held := readTestTx(t, ctx, a.db)
	_, err = held.ExecContext(ctx, "SELECT pg_current_xact_id()")
	require.NoError(t, err)
	require.NoError(t, a.RewriteEventData(ctx, "order-a", 1, []byte(`{"updated":true}`), adapters.Metadata{}))
	page, err := a.LoadFromPosition(ctx, 0, 1)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Equal(t, events[0].ID, page[0].ID)
	require.JSONEq(t, `{"updated":true}`, string(page[0].Data))
	rest, err := a.LoadFromPosition(ctx, page[0].GlobalPosition, 10)
	require.NoError(t, err)
	require.Len(t, rest, 1)
	require.Equal(t, events[1].ID, rest[0].ID)
}

func TestFilteredFeedExtendsPastPriorFence(t *testing.T) {
	a := setupIntegrationTest(t)
	ctx := t.Context()
	pin := readTestTx(t, ctx, a.db)
	_, err := pin.ExecContext(ctx, "SELECT pg_current_xact_id()")
	require.NoError(t, err)
	batch, err := a.Append(ctx, "order-a", []adapters.EventRecord{
		{Type: "Other", Data: []byte("{}")},
		{Type: "First", Data: []byte("{}")},
		{Type: "Second", Data: []byte("{}")},
	}, adapters.NoStream)
	require.NoError(t, err)
	// Establish a pending fence at the first match, then let it settle.
	onlyFirst := adapters.FeedFilter{EventTypes: []string{"First"}}
	page, err := a.LoadFromPositionFiltered(ctx, 0, 10, onlyFirst)
	require.NoError(t, err)
	require.Equal(t, batch[1:2], page)
	require.NoError(t, pin.Rollback())

	both := adapters.FeedFilter{EventTypes: []string{"First", "Second"}}
	page, err = a.LoadFromPositionFiltered(ctx, 0, 10, both)
	require.NoError(t, err)
	require.Equal(t, batch[1:], page)
}

func TestFeedReverseXIDAndPositionOrder(t *testing.T) {
	a := setupIntegrationTest(t)
	ctx := t.Context()
	// The higher position is written by the older transaction. Its xmin
	// would pass the old per-row transaction-age filter.
	high := readTestTx(t, ctx, a.db)
	_, err := high.ExecContext(ctx, "SELECT pg_current_xact_id()")
	require.NoError(t, err)
	low := readTestTx(t, ctx, a.db)
	insert := "INSERT INTO " + a.schemaQ + `.events (stream_id,version,event_type,data) VALUES ($1,1,$2,'{}')`
	_, err = low.ExecContext(ctx, insert, "order-low", "First")
	require.NoError(t, err)
	_, err = high.ExecContext(ctx, insert, "order-high", "Second")
	require.NoError(t, err)
	require.NoError(t, high.Commit())
	filter := adapters.FeedFilter{EventTypes: []string{"Second"}}
	for _, committed := range []bool{false, true} {
		if committed {
			require.NoError(t, low.Commit())
		}
		page, err := a.LoadFromPosition(ctx, 0, 10)
		require.NoError(t, err)
		narrow, err := a.LoadFromPositionFiltered(ctx, 0, 1, filter)
		require.NoError(t, err)
		category, err := a.loadCategoryEvents(ctx, "order", 0, 10)
		require.NoError(t, err)
		require.Equal(t, page, category)
		if !committed {
			require.Empty(t, page)
			require.Empty(t, narrow)
			continue
		}
		require.Len(t, page, 2)
		require.Equal(t, "First", page[0].Type)
		require.Equal(t, page[1:], narrow)
	}
}

func TestAppendUnrelatedUniqueConstraint(t *testing.T) {
	a := setupIntegrationTest(t)
	ctx := t.Context()
	_, err := a.db.ExecContext(ctx, "CREATE UNIQUE INDEX one_type ON "+a.schemaQ+".events(event_type)")
	require.NoError(t, err)
	batch := []adapters.EventRecord{{Type: "Example", Data: []byte(`{}`)}}
	_, err = a.Append(ctx, "a", batch, 0)
	require.NoError(t, err)
	_, err = a.Append(ctx, "b", batch, 0)
	require.Error(t, err)
	require.NotErrorIs(t, err, adapters.ErrConcurrencyConflict)
	var driverErr *pgconn.PgError
	require.ErrorAs(t, err, &driverErr)
	require.Equal(t, "one_type", driverErr.ConstraintName)
	_, err = a.GetStreamInfo(ctx, "b")
	require.ErrorIs(t, err, adapters.ErrStreamNotFound)
}

// Simulate overlapping traffic so the table is never free of writers.
// A SELECT-only transaction on the primary must still cross a permanent gap.
func TestFeedSettlesRolledBackGapDuringNewWrites(t *testing.T) {
	a := setupIntegrationTest(t)
	ctx := t.Context()
	readerPool := getTestDBWithCleanup(t)
	readerPool.SetMaxOpenConns(1)
	_, err := readerPool.ExecContext(ctx, "SET default_transaction_read_only = on")
	require.NoError(t, err)
	reader, err := NewAdapterWithBorrowedDB(readerPool, WithSchema(a.schema))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	insert := "INSERT INTO " + a.schemaQ + ".events (stream_id,version,event_type,data) VALUES ($1,1,'E','{}')"
	// A second connection can pin the cluster snapshot even after low rolls back.
	pin := readTestTx(t, ctx, a.db)
	_, err = pin.ExecContext(ctx, "SELECT pg_current_xact_id()")
	require.NoError(t, err)
	low := readTestTx(t, ctx, a.db)
	_, err = low.ExecContext(ctx, insert, "low")
	require.NoError(t, err)
	batch, err := a.Append(ctx, "order-x", []adapters.EventRecord{{Type: "Created", Data: []byte("{}")}}, 0)
	require.NoError(t, err)
	page, err := reader.LoadFromPosition(ctx, 0, 10)
	require.NoError(t, err)
	require.Empty(t, page)
	later := readTestTx(t, ctx, a.db)
	_, err = later.ExecContext(ctx, insert, "later")
	require.NoError(t, err)
	require.NoError(t, low.Rollback())
	page, err = reader.LoadFromPosition(ctx, 0, 10)
	require.NoError(t, err)
	require.Empty(t, page)
	require.NoError(t, pin.Rollback())

	// Keep later open throughout. A moving fence would never make progress.
	page = awaitPageAfterRollback(t, reader, 0)
	require.Len(t, page, 1)
	require.Equal(t, batch[0].ID, page[0].ID)
	after, err := reader.LoadFromPosition(ctx, page[0].GlobalPosition, 10)
	require.NoError(t, err)
	require.Empty(t, after)
}

// Other test packages share PostgreSQL's snapshot horizon. Wait for older
// transactions to finish, but fail immediately on a load error or wrong page.
func awaitPageAfterRollback(t *testing.T, reader *PostgresAdapter, after uint64) []adapters.StoredEvent {
	t.Helper()
	var page []adapters.StoredEvent
	var err error
	require.Eventually(t, func() bool {
		page, err = reader.LoadFromPosition(t.Context(), after, 10)
		return err != nil || len(page) > 0
	}, 5*time.Second, 20*time.Millisecond, "feed did not advance beyond the rolled-back position")
	require.NoError(t, err)
	return page
}
