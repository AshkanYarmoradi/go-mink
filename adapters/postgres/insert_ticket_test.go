package postgres

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

type accessTicket struct {
	Digest  []byte `mink:"digest,pk"`
	Account string
	Purpose string
	Frozen  []byte
	Expires time.Time
	Used    *time.Time
}

type ticketAccount struct {
	ID      string `mink:"id,pk"`
	Paid    *time.Time
	Revoked *time.Time
	Data    []byte
}

func TestUpdateJoinedBytes(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	db := getTestDBWithCleanup(t)
	schema := createReadModelTestSchema(t, db)
	accounts := configuredModel[ticketAccount](t, db, schema, "accounts")
	tickets := configuredModel[accessTicket](t, db, schema, "tickets")
	sessions := quoteIdentifier(schema) + ".sessions"
	_, err := db.ExecContext(ctx, fmt.Sprintf(`CREATE TABLE %s (id text PRIMARY KEY, paid timestamptz, revoked timestamptz, data bytea);
	CREATE TABLE %s (digest bytea PRIMARY KEY, account text, purpose text, frozen bytea, expires timestamptz, used timestamptz);
	CREATE TABLE %s (account text NOT NULL)`, accounts.TableName(), tickets.TableName(), sessions))
	require.NoError(t, err)
	digest := []byte{0, 255, 1, 0}
	issue := InsertPlan{
		From: accounts.As("a"), Key: "buyer",
		Where: And(Where("a.Paid", mink.FilterOpIsNotNull, nil), Where("a.Revoked", mink.FilterOpIsNull, nil)),
		Rows: [][]mink.Assignment{{
			mink.Set("Digest", digest), mink.Set("Account", Column("a.ID")), mink.Set("Purpose", "read"),
			mink.Set("Frozen", Column("a.Data")), mink.Set("Expires", TransactionTime().Add(time.Hour)),
		}}, Conflict: []string{"Digest"},
	}
	absent, err := tickets.InsertOneReturning(ctx, issue)
	require.NoError(t, err)
	require.Nil(t, absent)
	_, err = db.ExecContext(ctx, "INSERT INTO "+accounts.TableName()+" VALUES ('buyer',now(),NULL,$1)", []byte{0, 2, 255})
	require.NoError(t, err)
	ticket, err := tickets.InsertOneReturning(ctx, issue)
	require.NoError(t, err)
	require.NotNil(t, ticket)
	require.Equal(t, digest, ticket.Digest)
	require.Equal(t, []byte{0, 2, 255}, ticket.Frozen)
	_, err = db.ExecContext(ctx, "UPDATE "+accounts.TableName()+" SET data=NULL")
	require.NoError(t, err)
	absent, err = tickets.InsertOneReturning(ctx, issue)
	require.NoError(t, err)
	require.Nil(t, absent)
	guard := func(purpose string) JoinedUpdate {
		return JoinedUpdate{Alias: "t", Joins: []Join{{Table: accounts.As("a"), On: "t.Account"}},
			Where: And(Where("t.Purpose", mink.FilterOpEq, purpose), Where("t.Used", mink.FilterOpIsNull, nil),
				Where("t.Expires", mink.FilterOpGt, TransactionTime()), issue.Where)}
	}
	mark := mink.Set("Used", TransactionTime())
	_, err = tickets.UpdateJoinedBytes(ctx, nil, guard("read"), mark)
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	for _, test := range []struct {
		name    string
		key     []byte
		purpose string
		change  string
	}{
		{"wrong token", []byte{0, 255, 1}, "read", ""},
		{"wrong purpose", digest, "write", ""},
		{"unpaid", digest, "read", "UPDATE " + accounts.TableName() + " SET paid=NULL"},
		{"revoked", digest, "read", "UPDATE " + accounts.TableName() + " SET revoked=now()"},
		{"expiry boundary", digest, "read", "UPDATE " + tickets.TableName() + " SET expires=now()"},
		{"expired", digest, "read", "UPDATE " + tickets.TableName() + " SET expires=now()-interval '1 microsecond'"},
	} {
		t.Run(test.name, func(t *testing.T) {
			tx, err := db.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback() }()
			if test.change != "" {
				_, err = tx.ExecContext(ctx, test.change)
				require.NoError(t, err)
			}
			got, err := tickets.WithTx(tx).UpdateJoinedBytes(ctx, test.key, guard(test.purpose), mark)
			require.NoError(t, err)
			require.Nil(t, got)
		})
	}
	for _, fail := range []bool{true, false} {
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		got, err := tickets.WithTx(tx).UpdateJoinedBytes(ctx, digest, guard("read"), mark)
		require.NoError(t, err)
		require.NotNil(t, got)
		require.NotNil(t, got.Used)
		require.Equal(t, "buyer", got.Account)
		require.Equal(t, ticket.Frozen, got.Frozen)
		if fail {
			_, err = tx.ExecContext(ctx, "INSERT INTO "+sessions+" VALUES (NULL)")
			require.Error(t, err)
			require.NoError(t, tx.Rollback())
			continue
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO "+sessions+" VALUES ($1)", got.Account)
		require.NoError(t, err)
		require.NoError(t, tx.Commit())
	}
	replay, err := tickets.UpdateJoinedBytes(ctx, digest, guard("read"), mark)
	require.NoError(t, err)
	require.Nil(t, replay)
	var count int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM "+sessions).Scan(&count))
	require.Equal(t, 1, count)
}
