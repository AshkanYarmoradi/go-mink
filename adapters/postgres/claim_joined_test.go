package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

type contact struct {
	ID, Status, Email string
	DeletedAt         *time.Time `mink:",nullable"`
	Banned, Locked    bool
}

type preference struct {
	UserID                              string `mink:"user_id,pk"`
	Locale                              string
	Consent                             bool
	Version, SyncedVersion, SyncVersion int64
	UpdatedAt                           time.Time
	Token                               *string    `mink:",nullable"`
	Until                               *time.Time `mink:",nullable"`
}

type delivery struct {
	ID, UserID, Kind, State string
	ConsentVersion          int64
	DueAt                   time.Time
	Token                   *string    `mink:",nullable"`
	Until                   *time.Time `mink:",nullable"`
}

type deliveryJob struct {
	ID, UserID, Kind, Token, Locale string
	Version                         int64
	Consent                         bool
}

type deliveryQueue struct {
	people *PostgresRepository[contact]
	prefs  *PostgresRepository[preference]
	mail   *PostgresRepository[delivery]
}

func newDeliveryQueue(t *testing.T) deliveryQueue {
	t.Helper()
	db := getTestDBWithCleanup(t)
	schema := WithReadModelSchema(createReadModelTestSchema(t, db))
	people, err := NewPostgresRepository[contact](db, schema)
	require.NoError(t, err)
	prefs, err := NewPostgresRepository[preference](db, schema)
	require.NoError(t, err)
	mail, err := NewPostgresRepository[delivery](db, schema)
	require.NoError(t, err)
	return deliveryQueue{people, prefs, mail}
}

func activeContact() Condition {
	return And(
		Where("u.DeletedAt", mink.FilterOpIsNull, nil),
		Where("u.Status", mink.FilterOpEq, "active"),
		Where("u.Banned", mink.FilterOpEq, false),
		Where("u.Locked", mink.FilterOpEq, false),
		Where("u.Email", mink.FilterOpNe, ""),
	)
}

func (d deliveryQueue) messages(now time.Time) ClaimQuery {
	prior := Exists(d.mail.As("w"), And(
		Where("w.UserID", mink.FilterOpEq, Column("m.UserID")),
		Where("w.Kind", mink.FilterOpEq, "welcome"),
		Where("w.State", mink.FilterOpEq, "accepted"),
	))
	return ClaimQuery{
		SelectQuery: SelectQuery{
			From:  d.mail.As("m"),
			Joins: []Join{{d.prefs.As("p"), "m.UserID"}, {d.people.As("u"), "p.UserID"}},
			Fields: map[string]string{
				"ID": "m.ID", "UserID": "m.UserID", "Kind": "m.Kind", "Token": "m.Token",
				"Version": "p.Version", "Consent": "p.Consent", "Locale": "p.Locale",
			},
			Where: And(activeContact(), Where("p.Consent", mink.FilterOpEq, true),
				Where("p.Version", mink.FilterOpEq, Column("p.SyncedVersion")),
				Where("m.State", mink.FilterOpEq, "pending"),
				Where("m.DueAt", mink.FilterOpLte, now),
				Where("m.DueAt", mink.FilterOpGt, now.Add(-24*time.Hour)),
				Or(Where("m.Kind", mink.FilterOpEq, "welcome"), prior)),
			OrderBy: []mink.OrderBy{{Field: "m.DueAt"}, {Field: "m.ID"}}, Limit: 1,
		},
		Lease: mink.LeaseFields{Token: "Token", Until: "Until"}, Now: now, Duration: 3 * time.Minute,
		VersionFrom: "p.Version", VersionInto: "ConsentVersion",
	}
}

func TestClaimJoinedEligibilityAndRevocation(t *testing.T) {
	d := newDeliveryQueue(t)
	ctx := t.Context()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		require.NoError(t, d.people.Insert(ctx, &contact{ID: id, Status: "active", Email: "address", Banned: id == "e"}))
		require.NoError(t, d.prefs.Insert(ctx, &preference{UserID: id, Consent: id != "d", Locale: "nl",
			Version: 7, SyncedVersion: 7, UpdatedAt: now}))
	}
	add := func(id, user, kind, state string, due time.Time) {
		require.NoError(t, d.mail.Insert(ctx, &delivery{ID: id, UserID: user, Kind: kind, State: state, DueAt: due}))
	}
	add("prior", "a", "welcome", "accepted", now)
	add("a", "a", "followup", "pending", now)
	add("b", "b", "welcome", "pending", now)
	add("c", "c", "followup", "pending", now) // no accepted welcome
	add("d", "d", "welcome", "pending", now)  // no consent
	add("e", "e", "welcome", "pending", now)  // banned
	add("early", "b", "welcome", "pending", now.Add(time.Hour))
	add("late", "b", "welcome", "pending", now.Add(-24*time.Hour))

	tx, err := d.mail.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	q := d.messages(now)
	q.From = d.mail.WithTx(tx).As("m")
	claimed, err := ClaimJoined[deliveryJob](ctx, q)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	job := claimed[0]
	require.NotEmpty(t, job.Token)
	require.Equal(t, deliveryJob{ID: "a", UserID: "a", Kind: "followup", Version: 7, Consent: true, Locale: "nl", Token: job.Token}, job)
	inside, err := d.mail.WithTx(tx).Get(ctx, "a")
	require.NoError(t, err)
	require.Equal(t, job.Version, inside.ConsentVersion)
	require.Equal(t, job.Token, *inside.Token)

	// A second connection can update the related preference while the
	// message remains locked. A concurrent claimant must skip the message.
	bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	next, err := ClaimJoined[deliveryJob](bounded, d.messages(now))
	require.NoError(t, err)
	require.Len(t, next, 1)
	require.Equal(t, "b", next[0].ID)
	ok, err := d.prefs.UpdateWhere(bounded, "a", mink.Where("Version", mink.FilterOpEq, 7),
		mink.Set("Consent", false), mink.Increment("Version", 1))
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, tx.Commit())

	// A fresh statement immediately before dispatch rejects the old snapshot.
	check := d.messages(now).SelectQuery
	check.Where = And(check.Where, Where("m.ID", mink.FilterOpEq, job.ID),
		Where("m.Token", mink.FilterOpEq, job.Token), Where("m.Until", mink.FilterOpGt, now),
		Where("m.ConsentVersion", mink.FilterOpEq, Column("p.Version")))
	eligible, err := Select[deliveryJob](ctx, check)
	require.NoError(t, err)
	require.Empty(t, eligible)
	rest, err := ClaimJoined[deliveryJob](ctx, d.messages(now))
	require.NoError(t, err)
	require.Empty(t, rest)
	for _, id := range []string{"prior", "c", "d", "e", "early", "late"} {
		row, err := d.mail.Get(ctx, id)
		require.NoError(t, err)
		require.Nil(t, row.Token)
		require.Nil(t, row.Until)
	}
}

func TestClaimJoinedConsentBeforeMail(t *testing.T) {
	d := newDeliveryQueue(t)
	ctx, now := t.Context(), claimOptions().Now.Truncate(time.Microsecond)
	require.NoError(t, d.people.Insert(ctx, &contact{ID: "a", Status: "active", Email: "address"}))
	require.NoError(t, d.prefs.Insert(ctx, &preference{UserID: "a", Version: 2, SyncedVersion: 1, UpdatedAt: now, Consent: true}))
	require.NoError(t, d.mail.Insert(ctx, &delivery{ID: "1", UserID: "a", Kind: "welcome", State: "pending", DueAt: now}))
	q := ClaimQuery{
		SelectQuery: SelectQuery{
			From: d.prefs.As("p"), Joins: []Join{{d.people.As("u"), "p.UserID"}},
			Where:   And(activeContact(), Where("p.SyncedVersion", mink.FilterOpLt, Column("p.Version"))),
			Fields:  map[string]string{"UserID": "p.UserID", "Token": "p.Token", "Version": "p.SyncVersion"},
			OrderBy: []mink.OrderBy{{Field: "p.UpdatedAt"}, {Field: "p.UserID"}}, Limit: 1,
		},
		Lease: mink.LeaseFields{Token: "Token", Until: "Until"}, Now: now, Duration: time.Minute,
		VersionFrom: "p.Version", VersionInto: "SyncVersion",
	}
	type syncJob struct {
		UserID, Token string
		Version       int64
	}
	work, err := ClaimJoined[syncJob](ctx, q)
	require.NoError(t, err)
	require.Len(t, work, 1)
	require.Equal(t, int64(2), work[0].Version)
	blocked, err := ClaimJoined[deliveryJob](ctx, d.messages(now))
	require.NoError(t, err)
	require.Empty(t, blocked)
	ack := func(j syncJob) bool {
		lease := mink.Lease{ID: j.UserID, Fields: q.Lease, Token: j.Token, Now: q.Now}
		ok, err := d.prefs.CompleteClaim(ctx, lease, mink.Where("Version", mink.FilterOpEq, j.Version), mink.Maximum("SyncedVersion", j.Version))
		require.NoError(t, err)
		return ok
	}
	ok, err := d.prefs.UpdateWhere(ctx, "a", mink.Where("Version", mink.FilterOpEq, 2), mink.Increment("Version", 1))
	require.NoError(t, err)
	require.True(t, ok)
	require.False(t, ack(work[0]))
	row, err := d.prefs.Get(ctx, "a")
	require.NoError(t, err)
	require.Equal(t, int64(1), row.SyncedVersion)
	require.Equal(t, work[0].Token, *row.Token)
	q.Now = now.Add(time.Minute)
	reclaimed, err := ClaimJoined[syncJob](ctx, q)
	require.NoError(t, err)
	require.Len(t, reclaimed, 1)
	require.Equal(t, int64(3), reclaimed[0].Version)
	require.True(t, ack(reclaimed[0]))
	mail, err := ClaimJoined[deliveryJob](ctx, d.messages(q.Now))
	require.NoError(t, err)
	require.Len(t, mail, 1)
	require.Equal(t, int64(3), mail[0].Version)
}

func TestClaimJoinedValidation(t *testing.T) {
	d := newDeliveryQueue(t)
	for _, edit := range []func(*ClaimQuery){
		func(q *ClaimQuery) { q.Where = Condition{} },
		func(q *ClaimQuery) { q.OrderBy[0].Field = "p.UpdatedAt" },
		func(q *ClaimQuery) { q.VersionFrom = "p.Missing" },
		func(q *ClaimQuery) { q.VersionInto = "Token" },
		func(q *ClaimQuery) { q.Fields["Token"] = "p.Locale" },
		func(q *ClaimQuery) { q.Fields["ID"] = "p.UserID" },
	} {
		q := d.messages(time.Now())
		edit(&q)
		_, _, _, err := buildJoinedClaim[deliveryJob](q)
		require.ErrorIs(t, err, mink.ErrInvalidQuery)
	}
}

func TestClaimJoinedMissingVersion(t *testing.T) {
	d := newDeliveryQueue(t)
	ctx, now := t.Context(), time.Now().UTC().Truncate(time.Microsecond)
	// Match a legacy table whose version is still being backfilled. The
	// projection intentionally omits the source, so scanning cannot catch NULL.
	_, err := d.mail.db.ExecContext(ctx, "ALTER TABLE "+d.prefs.TableName()+" ALTER COLUMN version DROP NOT NULL")
	require.NoError(t, err)
	require.NoError(t, d.prefs.Insert(ctx, &preference{UserID: "a", UpdatedAt: now}))
	_, err = d.mail.db.ExecContext(ctx, "UPDATE "+d.prefs.TableName()+" SET version = NULL")
	require.NoError(t, err)
	require.NoError(t, d.mail.Insert(ctx, &delivery{ID: "a", UserID: "a", State: "pending", DueAt: now}))
	q := d.messages(now)
	q.Joins = q.Joins[:1]
	q.Where = Where("m.State", mink.FilterOpEq, "pending")
	q.Fields = map[string]string{"ID": "m.ID", "Token": "m.Token"}
	jobs, err := ClaimJoined[struct{ ID, Token string }](ctx, q)
	require.NoError(t, err)
	require.Empty(t, jobs)
	row, err := d.mail.Get(ctx, "a")
	require.NoError(t, err)
	require.Nil(t, row.Token)
	require.Nil(t, row.Until)
}

func TestClaimJoinedNullableVersion(t *testing.T) {
	type revision struct {
		UserID  string `mink:"user_id,pk"`
		Version *int64 `mink:"version,nullable"`
	}
	type job struct {
		ID, Token string
		Observed  int64
	}
	d := newDeliveryQueue(t)
	ctx, now := t.Context(), claimOptions().Now.Truncate(time.Microsecond)
	revisions, err := NewPostgresRepository[revision](d.mail.db, WithReadModelSchema(d.mail.Schema()))
	require.NoError(t, err)
	for _, id := range []string{"a", "b"} {
		require.NoError(t, revisions.Insert(ctx, &revision{UserID: id}))
		require.NoError(t, d.mail.Insert(ctx, &delivery{ID: id, UserID: id, State: "pending", DueAt: now}))
	}
	q := d.messages(now)
	q.Joins = []Join{{revisions.As("p"), "m.UserID"}}
	q.Where = Where("m.State", mink.FilterOpEq, "pending")
	q.Fields = map[string]string{"ID": "m.ID", "Token": "m.Token", "Observed": "m.ConsentVersion"}
	jobs, err := ClaimJoined[job](ctx, q)
	require.NoError(t, err)
	require.Empty(t, jobs)

	// With a limit of one, the earlier NULL row must not hide a backfilled row.
	const version int64 = 1<<53 + 1
	ok, err := revisions.UpdateWhere(ctx, "b", mink.Where("Version", mink.FilterOpIsNull, nil), mink.Set("Version", version))
	require.NoError(t, err)
	require.True(t, ok)
	jobs, err = ClaimJoined[job](ctx, q)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.Equal(t, "b", jobs[0].ID)
	require.NotEmpty(t, jobs[0].Token)
	require.Equal(t, version, jobs[0].Observed)
	skipped, err := d.mail.Get(ctx, "a")
	require.NoError(t, err)
	require.Nil(t, skipped.Token)
	require.Nil(t, skipped.Until)
}

func TestClaimRetainedTokenAcknowledgement(t *testing.T) {
	d := newDeliveryQueue(t)
	ctx, now := t.Context(), time.Now().UTC().Truncate(time.Microsecond)
	require.NoError(t, d.prefs.Insert(ctx, &preference{
		UserID: "a", Version: 5, SyncedVersion: 3, SyncVersion: 4, Token: new("current"),
		Until: new(now.Add(time.Minute)), UpdatedAt: now,
	}))
	// Keep the token for idempotent lookups while clearing only the deadline.
	ack := func(token string, observed int64) bool {
		ok, err := d.prefs.UpdateWhere(ctx, "a", mink.And(
			mink.Where("Token", mink.FilterOpEq, token),
			mink.Where("Version", mink.FilterOpGte, observed),
		), mink.Maximum("SyncedVersion", observed), mink.Set("Until", nil))
		require.NoError(t, err)
		return ok
	}
	require.False(t, ack("replaced", 4))
	require.False(t, ack("current", 6))
	before, err := d.prefs.Get(ctx, "a")
	require.NoError(t, err)
	require.Equal(t, int64(3), before.SyncedVersion)
	require.NotNil(t, before.Until)
	require.True(t, ack("current", 4))
	require.True(t, ack("current", 4))
	after, err := d.prefs.Get(ctx, "a")
	require.NoError(t, err)
	require.Equal(t, int64(4), after.SyncedVersion)
	require.Less(t, after.SyncedVersion, after.Version)
	require.Nil(t, after.Until)
	require.Equal(t, "current", *after.Token)
}
