package postgres

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

type dispatchWorkspace struct {
	ID, OwnerType, OwnerID, Status string
	DeletedAt                      *time.Time `mink:",nullable"`
}

type dispatchProperty struct {
	ID, WorkspaceID string
	DeletedAt       *time.Time `mink:",nullable"`
}

type dispatchMembership struct {
	ID, UserID, OrganizationID string
	DeletedAt                  *time.Time `mink:",nullable"`
}

type dispatchFixture struct {
	deliveryQueue
	spaces     *PostgresRepository[dispatchWorkspace]
	properties *PostgresRepository[dispatchProperty]
	members    *PostgresRepository[dispatchMembership]
	job        deliveryJob
	now        time.Time
}

func newDispatchFixture(t *testing.T) dispatchFixture {
	t.Helper()
	ctx, now := t.Context(), claimOptions().Now.Truncate(time.Microsecond)
	d := newDeliveryQueue(t)
	db, schema := d.mail.db, WithReadModelSchema(d.mail.Schema())
	spaces, err := NewPostgresRepository[dispatchWorkspace](db, schema)
	require.NoError(t, err)
	properties, err := NewPostgresRepository[dispatchProperty](db, schema)
	require.NoError(t, err)
	members, err := NewPostgresRepository[dispatchMembership](db, schema)
	require.NoError(t, err)
	require.NoError(t, d.people.Insert(ctx, &contact{ID: "a", Status: "active", Email: "address"}))
	require.NoError(t, d.prefs.Insert(ctx, &preference{UserID: "a", Version: 4, SyncedVersion: 4, Consent: true, UpdatedAt: now}))
	require.NoError(t, d.mail.Insert(ctx, &delivery{ID: "prior", UserID: "a", Kind: "welcome", State: "accepted", DueAt: now}))
	require.NoError(t, d.mail.Insert(ctx, &delivery{ID: "next", UserID: "a", Kind: "followup", State: "pending", DueAt: now}))
	jobs, err := ClaimJoined[deliveryJob](ctx, d.messages(now))
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	return dispatchFixture{d, spaces, properties, members, jobs[0], now}
}

// Dispatch rechecks current eligibility in the statement that moves the job
// out of pending. Only a returned row in the sending state permits delivery.
func (d dispatchFixture) guard() JoinedUpdate {
	return JoinedUpdate{
		Alias: "m",
		Joins: []Join{{d.prefs.As("p"), "m.UserID"}, {d.people.As("u"), "m.UserID"}},
		Where: And(activeContact(),
			Where("p.Consent", mink.FilterOpEq, true),
			Where("p.Version", mink.FilterOpEq, Column("m.ConsentVersion")),
			Where("m.Token", mink.FilterOpEq, d.job.Token),
			Where("m.Until", mink.FilterOpGt, d.now),
			Where("m.State", mink.FilterOpEq, "pending"),
			Where("m.DueAt", mink.FilterOpGt, d.now.Add(-24*time.Hour))),
	}
}

func (d dispatchFixture) decision() mink.Assignment {
	member := Exists(d.members.As("r"), And(
		Where("r.UserID", mink.FilterOpEq, Column("m.UserID")),
		Where("r.OrganizationID", mink.FilterOpEq, Column("w.OwnerID")),
		Where("r.DeletedAt", mink.FilterOpIsNull, nil)))
	owns := Or(
		And(Where("w.OwnerType", mink.FilterOpEq, "user"), Where("w.OwnerID", mink.FilterOpEq, Column("m.UserID"))),
		And(Where("w.OwnerType", mink.FilterOpEq, "organization"), member))
	hasProperty := Exists(d.properties.As("x"), And(
		Where("x.WorkspaceID", mink.FilterOpEq, Column("w.ID")),
		Where("x.DeletedAt", mink.FilterOpIsNull, nil)))
	occupied := Exists(d.spaces.As("w"), And(owns, hasProperty,
		Where("w.DeletedAt", mink.FilterOpIsNull, nil), Where("w.Status", mink.FilterOpEq, "active")))
	return Case("State", And(Where("m.Kind", mink.FilterOpEq, "followup"), occupied), "suppressed", "sending")
}

func TestDispatchJoinedDecisionAndRollback(t *testing.T) {
	d := newDispatchFixture(t)
	ctx := t.Context()
	before, err := d.mail.Get(ctx, d.job.ID)
	require.NoError(t, err)
	for _, tc := range []struct {
		name, ownerType, owner                           string
		spaceDeleted, propertyDeleted, membershipDeleted *time.Time
		want                                             string
	}{
		{"own workspace", "user", "a", nil, nil, nil, "suppressed"},
		{"organization member", "organization", "org", nil, nil, nil, "suppressed"},
		{"other user", "user", "b", nil, nil, nil, "sending"},
		{"other organization", "organization", "other", nil, nil, nil, "sending"},
		{"former member", "organization", "org", nil, nil, &d.now, "sending"},
		{"deleted property", "user", "a", nil, &d.now, nil, "sending"},
		{"deleted workspace", "user", "a", &d.now, nil, nil, "sending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := d.mail.db.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback() }()
			require.NoError(t, d.spaces.WithTx(tx).Insert(ctx, &dispatchWorkspace{
				ID: "w", OwnerType: tc.ownerType, OwnerID: tc.owner, Status: "active", DeletedAt: tc.spaceDeleted}))
			require.NoError(t, d.properties.WithTx(tx).Insert(ctx, &dispatchProperty{ID: "x", WorkspaceID: "w", DeletedAt: tc.propertyDeleted}))
			require.NoError(t, d.members.WithTx(tx).Insert(ctx, &dispatchMembership{ID: "r", UserID: "a", OrganizationID: "org", DeletedAt: tc.membershipDeleted}))
			row, err := d.mail.WithTx(tx).UpdateJoined(ctx, d.job.ID, d.guard(), d.decision())
			require.NoError(t, err)
			want := *before
			want.State = tc.want
			require.Equal(t, &want, row)
			persisted, err := d.mail.WithTx(tx).Get(ctx, d.job.ID)
			require.NoError(t, err)
			require.Equal(t, row, persisted)
			require.NoError(t, tx.Rollback())
			unchanged, err := d.mail.Get(ctx, d.job.ID)
			require.NoError(t, err)
			require.Equal(t, before, unchanged)
		})
	}
}

func TestDispatchJoinedFences(t *testing.T) {
	d := newDispatchFixture(t)
	ctx := t.Context()
	before, err := d.mail.Get(ctx, d.job.ID)
	require.NoError(t, err)
	rejected := func(q JoinedUpdate) {
		t.Helper()
		row, err := d.mail.UpdateJoined(ctx, d.job.ID, q, d.decision())
		require.NoError(t, err)
		require.Nil(t, row)
		stored, err := d.mail.Get(ctx, d.job.ID)
		require.NoError(t, err)
		require.Equal(t, before, stored)
	}
	stale := d
	stale.job.Token = "superseded"
	rejected(stale.guard())
	expired := d
	expired.now = *before.Until
	rejected(expired.guard())

	// Consent is revoked and then restored at a different version. Neither
	// change permits the worker to act on its earlier claim.
	ok, err := d.prefs.UpdateWhere(ctx, d.job.UserID, mink.Where("Version", mink.FilterOpEq, d.job.Version), mink.Set("Consent", false))
	require.NoError(t, err)
	require.True(t, ok)
	rejected(d.guard())
	ok, err = d.prefs.UpdateWhere(ctx, d.job.UserID, mink.Where("Consent", mink.FilterOpEq, false), mink.Set("Consent", true), mink.Increment("Version", 1))
	require.NoError(t, err)
	require.True(t, ok)
	rejected(d.guard())
}

func TestDispatchJoinedConcurrentWorkers(t *testing.T) {
	d := newDispatchFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	first, err := d.mail.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = first.Rollback() }()
	winner, err := d.mail.WithTx(first).UpdateJoined(ctx, d.job.ID, d.guard(), d.decision())
	require.NoError(t, err)
	require.NotNil(t, winner)
	require.Equal(t, "sending", winner.State)

	second, err := d.mail.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	require.NoError(t, err)
	defer func() { _ = second.Rollback() }()
	var pid int
	require.NoError(t, second.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid))
	done := make(chan error, 1)
	var duplicate *delivery
	go func() {
		var err error
		duplicate, err = d.mail.WithTx(second).UpdateJoined(ctx, d.job.ID, d.guard(), d.decision())
		done <- err
	}()
	// Force the second statement to see a pending row and wait for its lock.
	// PostgreSQL must recheck the state predicate after the winner commits.
	require.Eventually(t, func() bool {
		var waiting bool
		err := first.QueryRowContext(ctx, "SELECT pg_backend_pid() = ANY(pg_blocking_pids($1))", pid).Scan(&waiting)
		return err == nil && waiting
	}, 5*time.Second, 5*time.Millisecond)
	require.NoError(t, first.Commit())
	require.NoError(t, <-done)
	require.Nil(t, duplicate)
	require.NoError(t, second.Commit())
	stored, err := d.mail.Get(ctx, d.job.ID)
	require.NoError(t, err)
	require.Equal(t, winner, stored)
}
