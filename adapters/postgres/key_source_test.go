package postgres

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

type historicalOffer struct {
	ID      string `mink:"offer_id,pk"`
	Payload []byte
}

type purchaseRecord struct {
	ID       string `mink:"id,pk"`
	Offer    string
	Snapshot []byte
	Expires  time.Time
	Winner   *string `mink:"winner,nullable"`
}

type purchaseEvent struct {
	ID      string `mink:"id,pk"`
	Attempt string `mink:"attempt,unique"`
}

func TestSourceAssignmentSettlement(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	db := getTestDBWithCleanup(t)
	schema := WithReadModelSchema(createReadModelTestSchema(t, db))
	orders, err := NewPostgresRepository[purchaseRecord](db, schema)
	require.NoError(t, err)
	quotes, err := NewPostgresRepository[historicalOffer](db, schema)
	require.NoError(t, err)
	events, err := NewPostgresRepository[purchaseEvent](db, schema)
	require.NoError(t, err)
	expires := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	const winning = "earlier'offer"
	for _, offer := range []string{winning, "newer"} {
		require.NoError(t, quotes.Insert(ctx, &historicalOffer{offer, []byte(offer)}))
	}
	for _, order := range []string{"a", "b"} {
		require.NoError(t, orders.Insert(ctx, &purchaseRecord{order, "newer", []byte("newer"), expires, nil}))
	}
	settle := func(id, attempt, offer string, expiry *time.Time) (*purchaseRecord, error) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return nil, err
		}
		defer func() { _ = tx.Rollback() }()
		patch := []mink.Assignment{
			mink.Set("Winner", attempt), mink.Set("Offer", offer),
			mink.Set("Snapshot", FromKey(quotes.As("q"), offer, "Payload")),
		}
		if expiry != nil {
			patch = append(patch, mink.Set("Expires", expiry))
		}
		order, err := orders.WithTx(tx).UpdateJoined(ctx, id, JoinedUpdate{
			Alias: "p", Where: Where("p.Winner", mink.FilterOpIsNull, nil),
		}, patch...)
		if err != nil || order == nil {
			return order, err
		}
		if err := events.WithTx(tx).Insert(ctx, &purchaseEvent{ID: id, Attempt: attempt}); err != nil {
			return nil, err
		}
		return order, tx.Commit()
	}
	_, err = settle("a", "first", "missing", nil)
	require.Equal(t, "23502", pgErrorCode(err))
	row, err := settle("a", "first", winning, nil)
	require.NoError(t, err)
	require.Equal(t, []byte(winning), row.Snapshot)
	require.True(t, row.Expires.Equal(expires))
	for _, attempt := range []string{"first", "loser"} {
		got, err := settle("a", attempt, "newer", new(expires.Add(time.Hour)))
		require.NoError(t, err)
		require.Nil(t, got)
	}
	stored, err := orders.Get(ctx, "a")
	require.NoError(t, err)
	require.Equal(t, row, stored)
	// A conflicting event must roll back a successful copy.
	_, err = settle("b", "first", winning, nil)
	require.ErrorIs(t, err, mink.ErrAlreadyExists)
	original, err := orders.Get(ctx, "b")
	require.NoError(t, err)
	require.Nil(t, original.Winner)
	require.Equal(t, []byte("newer"), original.Snapshot)
	replacement := expires.Add(time.Hour)
	row, err = settle("b", "another", winning, &replacement)
	require.NoError(t, err)
	require.True(t, row.Expires.Equal(replacement))
}

func TestSourceAssignmentCardinality(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	db := getTestDBWithCleanup(t)
	schema := createReadModelTestSchema(t, db)
	orders, err := NewPostgresRepository[purchaseRecord](db, WithReadModelSchema(schema))
	require.NoError(t, err)
	require.NoError(t, orders.Insert(ctx, &purchaseRecord{
		ID: "a", Offer: "old", Snapshot: []byte("old"), Expires: time.Now(), Winner: new("old"),
	}))
	// Simulate an externally managed table missing its declared unique key.
	source := configuredModel[historicalOffer](t, db, schema, "offers")
	_, err = db.ExecContext(ctx, "CREATE TABLE "+source.TableName()+" (offer_id text, payload bytea)")
	require.NoError(t, err)
	copyOffer := func() (*purchaseRecord, error) {
		return orders.UpdateJoined(ctx, "a", JoinedUpdate{
			Alias: "o", Where: Where("o.Offer", mink.FilterOpEq, "old"),
		}, mink.Set("Winner", FromKey(source.As("s"), "next", "ID")))
	}
	row, err := copyOffer()
	require.NoError(t, err)
	require.Nil(t, row.Winner)
	for range 2 {
		require.NoError(t, source.Insert(ctx, &historicalOffer{ID: "next"}))
	}
	_, err = copyOffer()
	require.Equal(t, "21000", pgErrorCode(err))
	stored, err := orders.Get(ctx, "a")
	require.NoError(t, err)
	require.Nil(t, stored.Winner)
}

func TestSourceAssignmentValidation(t *testing.T) {
	type noKey struct {
		ID      string
		Payload []byte
	}
	type compositeKey struct {
		A       string `mink:"a,pk"`
		B       string `mink:"b,pk"`
		Payload []byte
	}
	type numericKey struct {
		ID      int64 `mink:"id,pk"`
		Payload []byte
	}
	db := new(sql.DB)
	orders := configuredModel[purchaseRecord](t, db, "public", "orders")
	quotes := configuredModel[historicalOffer](t, db, "public", "quotes")
	q := JoinedUpdate{Alias: "o", Where: Where("o.Winner", mink.FilterOpIsNull, nil)}
	for _, src := range []Relation{
		{}, quotes.As("o"), quotes.As("bad alias"), quotes.WithTx(nil).As("q"),
		configuredModel[noKey](t, db, "public", "q").As("q"),
		configuredModel[numericKey](t, db, "public", "q").As("q"),
		configuredModel[compositeKey](t, db, "public", "q").As("q"),
		configuredModel[historicalOffer](t, new(sql.DB), "public", "q").As("q"),
	} {
		_, _, err := orders.buildJoinedUpdate(db, "o", q, []mink.Assignment{mink.Set("Snapshot", FromKey(src, "id", "Payload"))})
		require.ErrorIs(t, err, mink.ErrInvalidQuery)
	}
	for _, change := range []mink.Assignment{
		mink.Set("Snapshot", FromKey(quotes.As("q"), "id", "absent")),
		mink.Set("Snapshot", FromKey(quotes.As("q"), "id", "ID")),
		mink.Set("ID", FromKey(quotes.As("q"), "id", "ID")),
		mink.SetIfNull("Snapshot", FromKey(quotes.As("q"), "id", "Payload")),
	} {
		_, _, err := orders.buildJoinedUpdate(db, "o", q, []mink.Assignment{change})
		require.ErrorIs(t, err, mink.ErrInvalidQuery)
	}
}

func TestReservationClock(t *testing.T) {
	type reservation struct {
		Digest  []byte `mink:"digest,pk"`
		Owner   string
		Expires time.Time
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	db := getTestDBWithCleanup(t)
	r, err := NewPostgresRepository[reservation](db, WithReadModelSchema(createReadModelTestSchema(t, db)))
	require.NoError(t, err)
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	var start time.Time
	require.NoError(t, tx.QueryRowContext(ctx, "SELECT now()").Scan(&start))
	patch := func(owner string, expiry time.Time) mink.UpsertPatch {
		return mink.UpsertPatch{
			Conflict: []string{"Digest"}, Insert: []mink.Assignment{mink.Set("Digest", []byte{0, 1}), mink.Set("Owner", owner), mink.Set("Expires", expiry)},
			Update: []mink.Assignment{mink.Set("Expires", Column("target.Expires"))},
		}
	}
	guard := func(clock clockValue) Condition {
		return And(Where("target.Owner", mink.FilterOpEq, Column("excluded.Owner")), Where("target.Expires", mink.FilterOpGt, clock))
	}
	// A deadline exactly at transaction start is expired.
	_, err = r.WithTx(tx).UpsertWhen(ctx, patch("a", start), guard(TransactionTime()))
	require.NoError(t, err)
	later := start.Add(time.Hour)
	row, err := r.WithTx(tx).UpsertWhen(ctx, patch("a", later), guard(TransactionTime()))
	require.NoError(t, err)
	require.Nil(t, row)
	// Pin the deadline strictly between transaction time and a later wall
	// reading. Wait on the server clock condition, not a local sleep.
	expiry := start.Add(time.Millisecond)
	_, err = tx.ExecContext(ctx, "UPDATE "+r.TableName()+" SET expires=$1", expiry)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		var passed bool
		return tx.QueryRowContext(ctx, "SELECT clock_timestamp() > $1", expiry).Scan(&passed) == nil && passed
	}, time.Second, time.Millisecond)
	for _, tc := range []struct {
		owner    string
		clock    clockValue
		accepted bool
	}{
		{"b", TransactionTime(), false}, {"a", TransactionTime(), true}, {"a", WallTime(), false},
		{"a", TransactionTime().Add(time.Millisecond), false},
	} {
		row, err = r.WithTx(tx).UpsertWhen(ctx, patch(tc.owner, later), guard(tc.clock))
		require.NoError(t, err)
		require.Equal(t, tc.accepted, row != nil)
		if row != nil {
			require.True(t, row.Expires.Equal(expiry))
		}
	}
	require.NoError(t, tx.Rollback())
}
