package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

type choice struct {
	Subject string `mink:"subject,pk"`
	Enabled bool
	Locale  *string    `mink:"locale,nullable"`
	Version int64      `mink:"version,default=1"`
	Started *time.Time `mink:"started,nullable"`
	Changed time.Time
	Synced  int64 `mink:"synced,default=0"`
}

type choiceAudit struct {
	Subject string `mink:"subject,pk"`
	Version int64  `mink:"version,pk"`
	Enabled bool
	Locale  *string `mink:"locale,nullable"`
}

type scheduledJob struct {
	Subject string `mink:"subject,pk"`
	Kind    string `mink:"kind,pk"`
	Due     time.Time
	State   string
}

type choiceStore struct {
	choices *PostgresRepository[choice]
	audit   *PostgresRepository[choiceAudit]
	jobs    *PostgresRepository[scheduledJob]
}

func configuredModel[T any](t *testing.T, db *sql.DB, schema, name string) *PostgresRepository[T] {
	t.Helper()
	r, err := NewPostgresRepository[T](db, WithReadModelSchema(schema), WithTableName(name), WithAutoMigrate(false))
	require.NoError(t, err)
	return r
}

func newChoiceStore(t *testing.T) choiceStore {
	t.Helper()
	db := getTestDBWithCleanup(t)
	s := createReadModelTestSchema(t, db)
	r, err := NewPostgresRepository[choice](db, WithReadModelSchema(s))
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), fmt.Sprintf(`CREATE TABLE %[1]s.history (
 subject text, version bigint, enabled boolean, locale text, PRIMARY KEY(subject,version));
 CREATE TABLE %[1]s.jobs (subject text, kind text, due timestamptz NOT NULL,
 state text NOT NULL DEFAULT 'pending', PRIMARY KEY(subject,kind))`, quoteIdentifier(s)))
	require.NoError(t, err)
	return choiceStore{r, configuredModel[choiceAudit](t, db, s, "history"), configuredModel[scheduledJob](t, db, s, "jobs")}
}

func choicePatch(enabled bool, locale *string, now time.Time) mink.UpsertPatch {
	var started *time.Time
	if enabled {
		started = &now
	}
	differs := Or(Where("target.Enabled", IsDistinctFrom, Column("excluded.Enabled")),
		Where("target.Locale", IsDistinctFrom, Column("excluded.Locale")))
	begins := And(Where("target.Enabled", mink.FilterOpEq, false), Where("excluded.Enabled", mink.FilterOpEq, true))
	return mink.UpsertPatch{
		Conflict: []string{"Subject"},
		Insert:   []mink.Assignment{mink.Set("Subject", "s"), mink.Set("Enabled", enabled), mink.Set("Locale", locale), mink.Set("Started", started), mink.Set("Changed", now)},
		Update: []mink.Assignment{mink.Set("Enabled", Column("excluded.Enabled")), mink.Set("Locale", Column("excluded.Locale")),
			IncrementIf("Version", differs, 1), Case("Started", begins, Column("excluded.Changed"), Column("target.Started")),
			mink.Set("Changed", Column("excluded.Changed"))},
	}
}

func (s choiceStore) save(ctx context.Context, tx *sql.Tx, p mink.UpsertPatch) (*choice, error) {
	c, err := s.choices.WithTx(tx).UpsertReturning(ctx, p)
	if err != nil || c == nil {
		return c, err
	}
	_, err = s.audit.WithTx(tx).InsertIfAbsent(ctx, &choiceAudit{c.Subject, c.Version, c.Enabled, c.Locale})
	if err != nil || !c.Enabled {
		return c, err
	}
	for i, kind := range []string{"first", "later"} {
		due := c.Started.Add(time.Duration(i) * 24 * time.Hour)
		_, err = s.jobs.WithTx(tx).UpsertWhen(ctx, mink.UpsertPatch{
			Conflict: []string{"Subject", "Kind"},
			Insert:   []mink.Assignment{mink.Set("Subject", c.Subject), mink.Set("Kind", kind), mink.Set("Due", due)},
			Update:   []mink.Assignment{mink.Set("Due", Column("excluded.Due")), mink.Set("State", "pending")},
		}, And(Or(Where("target.State", mink.FilterOpEq, "pending"), Where("target.State", mink.FilterOpEq, "suppressed")),
			Where("target.Due", mink.FilterOpNe, Column("excluded.Due"))))
		if err != nil {
			return nil, err
		}
	}
	return c, nil
}

func TestConditionalUpsertLifecycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	s := newChoiceStore(t)
	db := s.choices.db
	observer, err := db.Conn(ctx)
	require.NoError(t, err)
	defer func() { _ = observer.Close() }()
	check := func(version int64, jobs int) {
		t.Helper()
		var latest, audits, scheduled int64
		err := observer.QueryRowContext(ctx, "SELECT (SELECT coalesce(max(version),0) FROM "+s.choices.TableName()+"),(SELECT count(*) FROM "+s.audit.TableName()+"),(SELECT count(*) FROM "+s.jobs.TableName()+")").Scan(&latest, &audits, &scheduled)
		require.NoError(t, err)
		require.Equal(t, version, latest)
		require.Equal(t, version, audits)
		require.EqualValues(t, jobs, scheduled)
	}
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	write := func(i int, enabled bool, locale *string, want int64) *choice {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		row, err := s.save(ctx, tx, choicePatch(enabled, locale, start.Add(time.Duration(i)*time.Hour)))
		require.NoError(t, err)
		require.NotNil(t, row)
		require.Equal(t, want, row.Version)
		if i == 0 {
			check(0, 0)
		}
		require.NoError(t, tx.Commit())
		return row
	}
	require.Nil(t, write(0, false, nil, 1).Started)
	check(1, 0)
	_, err = db.ExecContext(ctx, "UPDATE "+s.choices.TableName()+" SET synced=24")
	require.NoError(t, err)
	write(1, false, nil, 1)
	first := write(2, true, new("nl"), 2)
	require.True(t, first.Started.Equal(start.Add(2*time.Hour)))
	check(2, 2)
	_, err = db.ExecContext(ctx, "UPDATE "+s.jobs.TableName()+" SET state='accepted' WHERE kind='first'")
	require.NoError(t, err)
	for _, c := range []*choice{write(3, true, new("nl"), 2), write(4, true, nil, 3), write(5, false, new("en"), 4)} {
		require.True(t, c.Started.Equal(*first.Started))
		require.EqualValues(t, 24, c.Synced)
	}
	last := write(6, true, new("en"), 5)
	require.True(t, last.Started.Equal(start.Add(6*time.Hour)))
	check(5, 2)
	var due time.Time
	var state string
	for _, job := range []struct {
		kind, state string
		due         time.Time
	}{{"first", "accepted", *first.Started}, {"later", "pending", last.Started.Add(24 * time.Hour)}} {
		require.NoError(t, observer.QueryRowContext(ctx, "SELECT state,due FROM "+s.jobs.TableName()+" WHERE kind=$1", job.kind).Scan(&state, &due))
		require.Equal(t, job.state, state)
		require.True(t, due.Equal(job.due))
	}
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	c, err := s.save(ctx, tx, choicePatch(false, nil, start))
	require.NoError(t, err)
	require.EqualValues(t, 6, c.Version)
	_, err = tx.ExecContext(ctx, "SELECT 1 / 0")
	require.Equal(t, "22012", pgErrorCode(err))
	require.NoError(t, tx.Rollback())
	check(5, 2)
}

func TestConditionalUpsertConcurrent(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	s := newChoiceStore(t)
	type result struct {
		row *choice
		err error
	}
	const n = 8
	for _, same := range []bool{true, false} {
		txs := make([]*sql.Tx, n)
		for i := range txs {
			tx, err := s.choices.db.BeginTx(ctx, nil)
			require.NoError(t, err)
			t.Cleanup(func() { _ = tx.Rollback() })
			txs[i] = tx
		}
		start := make(chan struct{})
		results := make(chan result, n)
		for i, tx := range txs {
			go func() {
				<-start
				locale := "initial"
				if !same {
					locale = fmt.Sprint(i)
				}
				row, err := s.save(ctx, tx, choicePatch(true, &locale, time.Unix(int64(100+i), 0)))
				if err == nil {
					err = tx.Commit()
				} else {
					_ = tx.Rollback()
				}
				results <- result{row, err}
			}()
		}
		close(start)
		versions := make(map[int64]bool)
		for range n {
			res := <-results
			require.NoError(t, res.err)
			require.NotNil(t, res.row)
			versions[res.row.Version] = true
		}
		if same {
			require.Equal(t, map[int64]bool{1: true}, versions)
		} else {
			for i := int64(2); i <= n+1; i++ {
				require.True(t, versions[i])
			}
		}
	}
	var rows, distinct, latest int
	require.NoError(t, s.choices.db.QueryRowContext(ctx, "SELECT count(*),count(DISTINCT version),max(version) FROM "+s.audit.TableName()).Scan(&rows, &distinct, &latest))
	require.Equal(t, []int{n + 1, n + 1, n + 1}, []int{rows, distinct, latest})
}

func TestConditionalUpsertNumbersAndDefaults(t *testing.T) {
	s := newChoiceStore(t)
	ctx := t.Context()
	p := choicePatch(false, nil, time.Unix(100, 0))
	p.Insert = append(p.Insert, mink.Set("Version", int64(math.MinInt64)))
	p.Update = []mink.Assignment{IncrementIf("Version", Where("target.Enabled", mink.FilterOpEq, false), math.MaxInt64)}
	row, err := s.choices.UpsertReturning(ctx, p)
	require.NoError(t, err)
	require.EqualValues(t, math.MinInt64, row.Version)
	row, err = s.choices.UpsertReturning(ctx, p)
	require.NoError(t, err)
	require.EqualValues(t, -1, row.Version)
	p.Update[0] = IncrementIf("Version", Where("target.Enabled", mink.FilterOpEq, false), math.MinInt64)
	_, err = s.choices.UpsertReturning(ctx, p)
	require.Equal(t, "22003", pgErrorCode(err))
	p.Guard = new(mink.Where("Version", mink.FilterOpEq, 0))
	row, err = s.choices.UpsertReturning(ctx, p)
	require.NoError(t, err)
	require.Nil(t, row)
	p.Guard = nil
	p.Insert = p.Insert[:5]
	p.Update = []mink.Assignment{Case("Version", Where("target.Version", mink.FilterOpEq, -1), Column("excluded.Version"), 0)}
	for _, expected := range []int64{1, 0} {
		row, err = s.choices.UpsertReturning(ctx, p)
		require.NoError(t, err)
		require.Equal(t, expected, row.Version)
	}
}

func TestConditionalUpsertValidation(t *testing.T) {
	r := configuredModel[choice](t, new(sql.DB), "public", "choices")
	p := choicePatch(true, new("en"), time.Now())
	cond := Where("target.Enabled", mink.FilterOpEq, true)
	for _, a := range []mink.Assignment{
		mink.Set("Locale", Column("excluded.Absent")), mink.Set("Locale", Column("x.Locale")),
		mink.SetIfNull("Locale", Column("target.Locale")), mink.Set("Locale", Column("target.Enabled")),
		IncrementIf("Enabled", cond, 0), IncrementIf("Version", Condition{}, 1),
		Case("Missing", cond, nil, nil), Case("Locale", cond, "ok", 42),
		Case("Version", cond, Column("excluded.Locale"), 0), Case("Version", cond, mink.Increment("Version", 1).Value, 0),
		Case("Version", Where("target.Version", mink.FilterOpGt, WallTime()), 1, 0),
		Case("Version", Where("target.Changed", mink.FilterOpGt, TransactionTime().Add(1)), 1, 0),
	} {
		p.Update = []mink.Assignment{a}
		_, err := r.UpsertReturning(t.Context(), p)
		require.ErrorIs(t, err, mink.ErrInvalidQuery)
	}
	_, err := r.UpsertWhen(t.Context(), p, Condition{})
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
	p = choicePatch(true, nil, time.Now())
	p.Guard = new(mink.Where("Version", mink.FilterOpEq, 1))
	_, err = r.UpsertWhen(t.Context(), p, cond)
	require.ErrorIs(t, err, mink.ErrInvalidQuery)
}
