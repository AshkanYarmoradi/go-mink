package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

type claimJob struct {
	ID       string `mink:"job_id,pk"`
	State    string
	Priority int
	Version  int64
	Token    *string    `mink:"lease_token,nullable"`
	Until    *time.Time `mink:"lease_until,nullable"`
}

func claimOptions() mink.ClaimOptions {
	return mink.ClaimOptions{
		Eligible: mink.Where("State", mink.FilterOpEq, "ready"),
		OrderBy:  []mink.OrderBy{{Field: "Priority", Desc: true}, {Field: "job_id"}},
		Lease:    mink.LeaseFields{Token: "Token", Until: "lease_until"},
		Now:      time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.UTC),
		Duration: time.Minute, Limit: 2,
	}
}

func TestClaimValidation(t *testing.T) {
	// A nil database ensures invalid operations cannot reach the driver.
	repo, err := NewPostgresRepository[claimJob](nil, WithAutoMigrate(false))
	require.NoError(t, err)
	for name, modify := range map[string]func(*mink.ClaimOptions){
		"empty guard":             func(o *mink.ClaimOptions) { o.Eligible = mink.Predicate{} },
		"unknown guard":           func(o *mink.ClaimOptions) { o.Eligible = mink.Where("x", mink.FilterOpEq, 1) },
		"zero limit":              func(o *mink.ClaimOptions) { o.Limit = 0 },
		"negative limit":          func(o *mink.ClaimOptions) { o.Limit = -1 },
		"empty order":             func(o *mink.ClaimOptions) { o.OrderBy = nil },
		"duplicate order":         func(o *mink.ClaimOptions) { o.OrderBy[0].Field = "ID" },
		"missing key":             func(o *mink.ClaimOptions) { o.OrderBy = o.OrderBy[:1] },
		"unknown order":           func(o *mink.ClaimOptions) { o.OrderBy[0].Field = "priority DESC" },
		"unknown token":           func(o *mink.ClaimOptions) { o.Lease.Token = "lease_token = 1" },
		"wrong token type":        func(o *mink.ClaimOptions) { o.Lease.Token = "State" },
		"wrong deadline type":     func(o *mink.ClaimOptions) { o.Lease.Until = "Token" },
		"missing clock":           func(o *mink.ClaimOptions) { o.Now = time.Time{} },
		"zero duration":           func(o *mink.ClaimOptions) { o.Duration = 0 },
		"submicrosecond duration": func(o *mink.ClaimOptions) { o.Duration = time.Nanosecond },
	} {
		t.Run(name, func(t *testing.T) {
			opts := claimOptions()
			modify(&opts)
			_, err := repo.Claim(t.Context(), opts)
			require.ErrorIs(t, err, mink.ErrInvalidQuery)
		})
	}
	opts := claimOptions()
	opts.Eligible = mink.Where("State", mink.FilterOpEq, "worker's job")
	query, args, err := repo.claimSQL(opts)
	require.NoError(t, err)
	assert.NotContains(t, query, "worker's job")
	assert.Contains(t, args, "worker's job")
	assert.Contains(t, args, opts.Limit)
	assert.Contains(t, query, "FOR UPDATE OF q SKIP LOCKED")
	lease := mink.Lease{Fields: opts.Lease, ID: "a", Now: opts.Now}
	_, err = repo.ReleaseClaim(t.Context(), lease)
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	lease.Token = "t"
	_, err = repo.RenewClaim(t.Context(), lease, -time.Minute)
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	_, err = repo.CompleteClaim(t.Context(), lease, opts.Eligible)
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	_, err = repo.CompleteClaim(t.Context(), lease, mink.Predicate{}, mink.Set("State", "done"))
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	_, err = repo.CompleteClaim(t.Context(), lease, opts.Eligible, mink.Set("lease_token", "t"))
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
}

func TestClaimQueueConfiguration(t *testing.T) {
	type numberedJob struct {
		ID       int64
		State    string
		Priority int
		Token    *string    `mink:"lease_token,nullable"`
		Until    *time.Time `mink:"lease_until,nullable"`
	}
	queue, err := NewPostgresRepository[numberedJob](nil, WithAutoMigrate(false))
	require.NoError(t, err)
	_, err = queue.prepareClaim(claimOptions())
	require.ErrorIs(t, err, mink.ErrInvalidQuery)

	repo, err := NewPostgresRepository[claimJob](nil, WithAutoMigrate(false))
	require.NoError(t, err)
	_, err = repo.Claim(t.Context(), claimOptions())
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	_, err = repo.WithTx(nil).Claim(t.Context(), claimOptions())
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
}

func TestClaimDeadlineMapping(t *testing.T) {
	type mappedJob struct {
		ID       string `mink:"job_id,pk"`
		State    string
		Priority int
		Token    *string    `mink:"lease_token,nullable"`
		Default  *time.Time `mink:",nullable"`
		Short    *time.Time `mink:",nullable,type=timestamptz(6)"`
		Long     *time.Time `mink:",nullable,type=timestamp with time zone"`
		Precise  *time.Time `mink:",nullable,type=TIMESTAMP(6) WITH TIME ZONE"`
		Date     *time.Time `mink:",nullable,type=date"`
		Local    *time.Time `mink:",nullable,type=timestamp(6)"`
		Seconds  *time.Time `mink:",nullable,type=timestamptz(0)"`
		Millis   *time.Time `mink:",nullable,type=timestamp(3) with time zone"`
	}
	repo, err := NewPostgresRepository[mappedJob](nil, WithAutoMigrate(false))
	require.NoError(t, err)
	opts := claimOptions()
	for _, field := range []string{"Default", "Short", "Long", "Precise"} {
		opts.Lease.Until = field
		_, _, err := repo.claimSQL(opts)
		require.NoError(t, err, field)
	}
	for _, field := range []string{"Date", "Local", "Seconds", "Millis"} {
		opts.Lease.Until = field
		_, _, err := repo.claimSQL(opts)
		require.ErrorIs(t, err, mink.ErrInvalidQuery, field)
		lease := mink.Lease{Fields: opts.Lease, ID: "a", Token: "token", Now: opts.Now}
		_, err = repo.RenewClaim(t.Context(), lease, opts.Duration)
		require.ErrorIs(t, err, mink.ErrInvalidQuery, field)
	}
}

func setupClaimQueue(t *testing.T, ids ...string) *PostgresRepository[claimJob] {
	t.Helper()
	db := getTestDBWithCleanup(t)
	repo, err := NewPostgresRepository[claimJob](db, WithReadModelSchema(createReadModelTestSchema(t, db)))
	require.NoError(t, err)
	for _, id := range ids {
		require.NoError(t, repo.Insert(t.Context(), &claimJob{ID: id, State: "ready", Version: 1}))
	}
	return repo
}

func TestClaimSkipsEmptyKeyBeforeLimit(t *testing.T) {
	ctx, opts := t.Context(), claimOptions()
	repo := setupClaimQueue(t, "a", "b")
	require.NoError(t, repo.Insert(ctx, &claimJob{ID: "", State: "ready", Priority: 10}))
	opts.Limit = 1
	jobs, err := repo.Claim(ctx, opts)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.Equal(t, "a", jobs[0].ID)

	type claimed struct{ ID, Token string }
	next, err := ClaimJoined[claimed](ctx, ClaimQuery{
		SelectQuery: SelectQuery{
			From: repo.As("jobs"), Fields: map[string]string{"ID": "jobs.ID", "Token": "jobs.Token"},
			Where:   Where("jobs.State", mink.FilterOpEq, "ready"),
			OrderBy: []mink.OrderBy{{Field: "jobs.Priority", Desc: true}, {Field: "jobs.ID"}}, Limit: 1,
		},
		Lease: opts.Lease, Now: opts.Now, Duration: opts.Duration,
	})
	require.NoError(t, err)
	require.Len(t, next, 1)
	require.Equal(t, "b", next[0].ID)
	skipped, err := repo.Get(ctx, "")
	require.NoError(t, err)
	require.Nil(t, skipped.Token)
	require.Nil(t, skipped.Until)
}

func TestClaimUUIDKeyAndMicrosecondDeadline(t *testing.T) {
	type uuidJob struct {
		ID       string `mink:"job_id,pk,type=uuid"`
		State    string
		Priority int
		Token    *string    `mink:"lease_token,nullable,type=uuid"`
		Until    *time.Time `mink:"lease_until,nullable,type=timestamptz(6)"`
	}
	ctx, opts := t.Context(), claimOptions()
	db := getTestDBWithCleanup(t)
	repo, err := NewPostgresRepository[uuidJob](db, WithReadModelSchema(createReadModelTestSchema(t, db)))
	require.NoError(t, err)
	const id = "741b3698-d2c3-49eb-b11b-eb0094513fde"
	require.NoError(t, repo.Insert(ctx, &uuidJob{ID: id, State: "ready"}))
	opts.Duration = time.Microsecond
	jobs, err := repo.Claim(ctx, opts)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.Equal(t, id, jobs[0].ID)
	require.NotNil(t, jobs[0].Until)
	require.True(t, jobs[0].Until.Equal(opts.Now.Truncate(time.Microsecond).Add(time.Microsecond)))
	lease := mink.Lease{Fields: opts.Lease, ID: id, Token: *jobs[0].Token, Now: opts.Now}
	ok, err := repo.ReleaseClaim(ctx, lease)
	require.NoError(t, err)
	require.True(t, ok)
}

func TestClaimBatch(t *testing.T) {
	ctx, opts := t.Context(), claimOptions()
	repo := setupClaimQueue(t, "c", "a", "b")
	require.NoError(t, repo.Insert(ctx, &claimJob{ID: "d", State: "ready", Priority: 5}))
	require.NoError(t, repo.Insert(ctx, &claimJob{ID: "e", State: "done", Priority: 10}))
	tokens := make(map[string]bool)
	for _, want := range [][]string{{"d", "a"}, {"b", "c"}, {}} {
		jobs, err := repo.Claim(ctx, opts)
		require.NoError(t, err)
		require.Len(t, jobs, len(want))
		for i, job := range jobs {
			require.Equal(t, want[i], job.ID)
			require.NotNil(t, job.Token)
			require.NotEmpty(t, *job.Token)
			require.False(t, tokens[*job.Token])
			tokens[*job.Token] = true
			require.NotNil(t, job.Until)
			require.True(t, opts.Now.Truncate(time.Microsecond).Add(opts.Duration).Equal(*job.Until))
			stored, err := repo.Get(ctx, job.ID)
			require.NoError(t, err)
			require.Equal(t, job, stored)
		}
	}
	excluded, err := repo.Get(ctx, "e")
	require.NoError(t, err)
	require.Nil(t, excluded.Token)
	require.Nil(t, excluded.Until)
}

func TestClaimSkipLockedAndRollback(t *testing.T) {
	repo := setupClaimQueue(t, "a", "b")
	opts := claimOptions()
	opts.Limit = 1
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	locker, err := repo.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = locker.Rollback() }()
	var id string
	require.NoError(t, locker.QueryRowContext(ctx, "SELECT job_id FROM "+repo.TableName()+" ORDER BY job_id LIMIT 1 FOR UPDATE").Scan(&id))
	require.Equal(t, "a", id)

	worker, err := repo.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = worker.Rollback() }()
	jobs, err := repo.WithTx(worker).Claim(ctx, opts)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.Equal(t, "b", jobs[0].ID)
	inside, err := repo.WithTx(worker).Get(ctx, "b")
	require.NoError(t, err)
	require.Equal(t, jobs[0], inside)
	require.NoError(t, worker.Rollback())

	// The first row is still locked. Rolling back makes the second available.
	reclaimed, err := repo.Claim(ctx, opts)
	require.NoError(t, err)
	require.Len(t, reclaimed, 1)
	require.Equal(t, "b", reclaimed[0].ID)
	require.NotEqual(t, *jobs[0].Token, *reclaimed[0].Token)
	require.NoError(t, locker.Rollback())
	jobs, err = repo.Claim(ctx, opts)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.Equal(t, "a", jobs[0].ID)
}

func TestClaimConcurrentWorkers(t *testing.T) {
	const workers = 5
	opts := claimOptions()
	ids := make([]string, workers*opts.Limit)
	for i := range ids {
		ids[i] = fmt.Sprintf("job%d", i)
	}
	repo := setupClaimQueue(t, ids...)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var txs [workers]*sql.Tx
	var jobs [workers][]*claimJob
	var errs [workers]error
	var wg sync.WaitGroup
	for i := range txs {
		tx, err := repo.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		txs[i] = tx
	}
	start := make(chan struct{})
	for i, tx := range txs {
		wg.Go(func() {
			<-start
			jobs[i], errs[i] = repo.WithTx(tx).Claim(ctx, opts)
		})
	}
	close(start)
	wg.Wait() // Keep all row locks held until every session has claimed.
	var got []string
	for i, tx := range txs {
		require.NoError(t, errs[i])
		require.Len(t, jobs[i], opts.Limit)
		for _, job := range jobs[i] {
			got = append(got, job.ID)
		}
		require.NoError(t, tx.Commit())
	}
	require.ElementsMatch(t, ids, got)
	empty, err := repo.Claim(ctx, opts)
	require.NoError(t, err)
	require.Empty(t, empty)
}

func TestClaimLeaseFence(t *testing.T) {
	ctx, opts := t.Context(), claimOptions()
	repo := setupClaimQueue(t, "a")
	_, err := repo.db.ExecContext(ctx, "ALTER TABLE "+repo.TableName()+" ALTER COLUMN lease_token TYPE uuid USING lease_token::uuid")
	require.NoError(t, err)
	jobs, err := repo.Claim(ctx, opts)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	first := jobs[0]
	lease := mink.Lease{ID: first.ID, Token: *first.Token, Fields: opts.Lease, Now: opts.Now}
	ok, err := repo.RenewClaim(ctx, lease, time.Second)
	require.NoError(t, err)
	require.False(t, ok)
	ok, err = repo.RenewClaim(ctx, lease, 2*opts.Duration)
	require.NoError(t, err)
	require.True(t, ok)
	opts.Now = *first.Until
	empty, err := repo.Claim(ctx, opts)
	require.NoError(t, err)
	require.Empty(t, empty)

	opts.Now = opts.Now.Add(opts.Duration)
	lease.Now = opts.Now
	ok, err = repo.ReleaseClaim(ctx, lease)
	require.NoError(t, err)
	require.False(t, ok, "the owner has expired even before reclamation")
	jobs, err = repo.Claim(ctx, opts)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	current := jobs[0]
	require.NotEqual(t, lease.Token, *current.Token)
	guard := mink.Where("Version", mink.FilterOpEq, current.Version)
	ok, err = repo.CompleteClaim(ctx, lease, guard, mink.Set("State", "done"))
	require.NoError(t, err)
	require.False(t, ok)
	ok, err = repo.RenewClaim(ctx, lease, 2*opts.Duration)
	require.NoError(t, err)
	require.False(t, ok)
	ok, err = repo.ReleaseClaim(ctx, lease)
	require.NoError(t, err)
	require.False(t, ok)
	stored, err := repo.Get(ctx, lease.ID)
	require.NoError(t, err)
	require.Equal(t, current, stored)

	lease.Token = *current.Token
	ok, err = repo.UpdateWhere(ctx, lease.ID, guard, mink.Set("Version", int64(2)))
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = repo.CompleteClaim(ctx, lease, guard, mink.Set("State", "done"))
	require.NoError(t, err)
	require.False(t, ok, "the observed version is stale")
	stored, err = repo.Get(ctx, lease.ID)
	require.NoError(t, err)
	require.Equal(t, int64(2), stored.Version)
	require.Equal(t, current.State, stored.State)
	require.Equal(t, current.Token, stored.Token)
	require.Equal(t, current.Until, stored.Until)
	ok, err = repo.ReleaseClaim(ctx, lease)
	require.NoError(t, err)
	require.True(t, ok)
	jobs, err = repo.Claim(ctx, opts)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.Equal(t, int64(2), jobs[0].Version)
	lease.Token = *jobs[0].Token
	guard = mink.Where("Version", mink.FilterOpEq, jobs[0].Version)
	ok, err = repo.CompleteClaim(ctx, lease, guard, mink.Set("State", "done"))
	require.NoError(t, err)
	require.True(t, ok)
	stored, err = repo.Get(ctx, lease.ID)
	require.NoError(t, err)
	require.Equal(t, "done", stored.State)
	require.Nil(t, stored.Token)
	require.Nil(t, stored.Until)
}

func TestClaimBatchFailure(t *testing.T) {
	repo := setupClaimQueue(t, "a", "b")
	ctx := t.Context()
	_, err := repo.db.ExecContext(ctx, "ALTER TABLE "+repo.TableName()+" ADD CHECK (job_id <> 'b' OR lease_token IS NULL)")
	require.NoError(t, err)
	jobs, err := repo.Claim(ctx, claimOptions())
	require.Empty(t, jobs)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "23514", pgErr.Code)
	assertUnleased(t, repo)
}

func TestClaimScanRollback(t *testing.T) {
	repo := setupClaimQueue(t, "a", "b")
	ctx, opts := t.Context(), claimOptions()
	// Deliberate external schema drift makes the second returned job unreadable.
	_, err := repo.db.ExecContext(ctx, "ALTER TABLE "+repo.TableName()+" ALTER COLUMN state DROP NOT NULL")
	require.NoError(t, err)
	_, err = repo.db.ExecContext(ctx, "UPDATE "+repo.TableName()+" SET state = NULL WHERE job_id = 'b'")
	require.NoError(t, err)
	opts.Eligible = mink.Where("Priority", mink.FilterOpEq, 0)
	jobs, err := repo.Claim(ctx, opts)
	require.ErrorIs(t, err, mink.ErrNullColumn)
	require.Empty(t, jobs)
	var count int
	require.NoError(t, repo.db.QueryRowContext(ctx, "SELECT count(*) FROM "+repo.TableName()+
		" WHERE lease_token IS NULL AND lease_until IS NULL").Scan(&count))
	require.Equal(t, 2, count)
}

func TestClaimFenceTransactions(t *testing.T) {
	ctx, opts := t.Context(), claimOptions()
	repo := setupClaimQueue(t, "a")
	jobs, err := repo.Claim(ctx, opts)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	lease := mink.Lease{Fields: opts.Lease, ID: "a", Token: *jobs[0].Token, Now: opts.Now}
	for _, action := range []string{"complete", "release"} {
		t.Run(action, func(t *testing.T) {
			tx, err := repo.db.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer func() { _ = tx.Rollback() }()
			queue := repo.WithTx(tx)
			ok, err := queue.RenewClaim(ctx, lease, 2*opts.Duration)
			require.NoError(t, err)
			require.True(t, ok)
			if action == "complete" {
				ok, err = queue.CompleteClaim(ctx, lease, opts.Eligible, mink.Set("State", "done"))
			} else {
				ok, err = queue.ReleaseClaim(ctx, lease)
			}
			require.NoError(t, err)
			require.True(t, ok)
			row, err := queue.Get(ctx, lease.ID)
			require.NoError(t, err)
			require.Nil(t, row.Token)
			require.Nil(t, row.Until)
			require.NoError(t, tx.Rollback())
			stored, err := repo.Get(ctx, lease.ID)
			require.NoError(t, err)
			require.Equal(t, jobs[0], stored)
		})
	}
}

func assertUnleased(t *testing.T, repo *PostgresRepository[claimJob]) {
	t.Helper()
	stored, err := repo.GetAll(t.Context())
	require.NoError(t, err)
	require.NotEmpty(t, stored)
	for _, job := range stored {
		require.Nil(t, job.Token)
		require.Nil(t, job.Until)
	}
}

func TestClaimCancellation(t *testing.T) {
	repo := setupClaimQueue(t, "a", "b")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	// Pause the statement after both row updates. The table OID isolates this
	// fixture's advisory lock from all other test schemas.
	_, err := repo.db.ExecContext(ctx, fmt.Sprintf(`
		CREATE FUNCTION %s.block_claim() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			PERFORM pg_advisory_xact_lock(TG_RELID::bigint);
			RETURN NULL;
		END $$;
		CREATE TRIGGER wait_after_claim AFTER UPDATE ON %s
		FOR EACH STATEMENT EXECUTE FUNCTION %s.block_claim()`, repo.Schema(), repo.TableName(), repo.Schema()))
	require.NoError(t, err)
	locker, err := repo.db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = locker.Rollback() }()
	_, err = locker.ExecContext(ctx, "SELECT pg_advisory_xact_lock($1::regclass::oid::bigint)", repo.TableName())
	require.NoError(t, err)
	claimCtx, stop := context.WithCancel(ctx)
	defer stop()
	result := make(chan error, 1)
	go func() {
		_, err := repo.Claim(claimCtx, claimOptions())
		result <- err
	}()
	require.Eventually(t, func() bool {
		var waiting bool
		err := repo.db.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT FROM pg_locks WHERE locktype = 'advisory'
			AND objid = $1::regclass::oid AND NOT granted
		)`, repo.TableName()).Scan(&waiting)
		return err == nil && waiting
	}, 5*time.Second, 10*time.Millisecond)
	stop()
	require.ErrorIs(t, <-result, context.Canceled)
	require.NoError(t, locker.Rollback())
	assertUnleased(t, repo)
}
