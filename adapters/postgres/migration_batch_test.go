package postgres

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go-mink.dev/adapters"
)

func migrationBatch(files ...adapters.MigrationFile) adapters.MigrationBatch {
	return adapters.MigrationBatch{
		Lock:  adapters.MigrationLock{Key: time.Now().UnixNano(), Timeout: 5 * time.Second},
		Files: files,
		Verify: func(ctx context.Context, tx adapters.MigrationQuerier, _ string) error {
			var n int
			return tx.QueryRowContext(ctx, "SELECT 1").Scan(&n)
		},
	}
}

func TestMigrationBatchValidation(t *testing.T) {
	// No database access is possible. Each case must fail before BeginTx.
	a := &PostgresAdapter{}
	ctx := t.Context()
	file := adapters.MigrationFile{Name: "001", SQL: "SELECT 1"}
	for _, tc := range []struct {
		name string
		edit func(*adapters.MigrationBatch)
	}{
		{"nil verifier", func(b *adapters.MigrationBatch) { b.Verify = nil }},
		{"qualified journal", func(b *adapters.MigrationBatch) { b.Journal = "other.history" }},
		{"unsafe journal", func(b *adapters.MigrationBatch) { b.Journal = "x; DROP TABLE y" }},
		{"overlong journal", func(b *adapters.MigrationBatch) { b.Journal = strings.Repeat("x", 64) }},
		{"missing timeout", func(b *adapters.MigrationBatch) { b.Lock.Timeout = 0 }},
		{"fractional timeout", func(b *adapters.MigrationBatch) { b.Lock.Timeout += time.Microsecond }},
		{"excessive timeout", func(b *adapters.MigrationBatch) { b.Lock.Timeout = 30 * 24 * time.Hour }},
		{"blank name", func(b *adapters.MigrationBatch) { b.Files[0].Name = " " }},
		{"nul name", func(b *adapters.MigrationBatch) { b.Files[0].Name = "bad\x00name" }},
		{"duplicate name", func(b *adapters.MigrationBatch) { b.Files = append(b.Files, file) }},
		{"unordered names", func(b *adapters.MigrationBatch) { b.Files[0].Name = "003" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			batch := migrationBatch(file, adapters.MigrationFile{Name: "002", SQL: "SELECT 2"})
			tc.edit(&batch)
			require.Error(t, a.ApplyMigrationBatch(ctx, batch))
		})
	}
	batch := migrationBatch(file)
	require.Error(t, a.WithMigrationLock(ctx, batch.Lock, nil))
	a.closed.Store(true)
	require.ErrorIs(t, a.ApplyMigrationBatch(ctx, batch), ErrAdapterClosed)
	require.ErrorIs(t, a.WithMigrationLock(ctx, batch.Lock, func(context.Context) error { return nil }), ErrAdapterClosed)
}

func newMigrationBatchAdapter(t *testing.T) *PostgresAdapter {
	t.Helper()
	db := getTestDBWithCleanup(t)
	schema := newTestSchema()
	t.Cleanup(func() { cleanupSchema(t, db, schema) })
	return newTestAdapter(t, db, WithSchema(schema))
}

func TestMigrationBatch_AppliesOnce(t *testing.T) {
	ctx := t.Context()
	a := newMigrationBatchAdapter(t)
	items := quoteQualifiedTable(a.schema, "items")
	journal := quoteQualifiedTable(a.schema, "schema_migrations")
	batch := migrationBatch()
	// A direct operator run also takes the advisory lock inside the DO block.
	batch.Files = []adapters.MigrationFile{
		{Name: "001_items.sql", SQL: fmt.Sprintf(`DO $build$ BEGIN
			PERFORM pg_advisory_xact_lock(%d);
			CREATE TABLE %s (writer int);
			INSERT INTO %s VALUES (pg_backend_pid());
		END $build$;`, batch.Lock.Key, items, items)},
		{Name: "002_owner's_label.sql", SQL: "ALTER TABLE " + items + " ADD COLUMN label text DEFAULT 'ready';\r\n"},
	}

	var verified []string
	batch.Verify = func(ctx context.Context, tx adapters.MigrationQuerier, name string) error {
		var sameSession bool
		var recorded int
		err := tx.QueryRowContext(ctx, "SELECT writer = pg_backend_pid(), (SELECT count(*) FROM "+journal+") FROM "+items).Scan(&sameSession, &recorded)
		require.NoError(t, err)
		require.True(t, sameSession)
		require.Equal(t, len(verified), recorded)
		verified = append(verified, name)
		return nil
	}

	require.NoError(t, a.ApplyMigrationBatch(ctx, batch))
	require.NoError(t, a.ApplyMigrationBatch(ctx, batch))
	require.Equal(t, []string{batch.Files[0].Name, batch.Files[1].Name}, verified)
	var label string
	require.NoError(t, a.db.QueryRowContext(ctx, "SELECT label FROM "+items).Scan(&label))
	require.Equal(t, "ready", label)
	for _, f := range batch.Files {
		var digest string
		err := a.db.QueryRowContext(ctx, "SELECT sha256 FROM "+journal+" WHERE name = $1 AND applied_at IS NOT NULL", f.Name).Scan(&digest)
		require.NoError(t, err)
		require.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte(f.SQL))), digest)
	}
}

func TestMigrationBatch_FilenameByteOrder(t *testing.T) {
	// These sort in reverse order in a WIN1252 database with a UTF-8 client.
	a := newMigrationBatchAdapter(t)
	batch := migrationBatch(
		adapters.MigrationFile{Name: "001_é.sql", SQL: "SELECT 1"},
		adapters.MigrationFile{Name: "001_€.sql", SQL: "SELECT 2"},
	)
	require.NoError(t, a.ApplyMigrationBatch(t.Context(), batch))
	batch.Verify = func(context.Context, adapters.MigrationQuerier, string) error {
		return errors.New("already verified")
	}
	require.NoError(t, a.ApplyMigrationBatch(t.Context(), batch))
}

func TestMigrationBatch_DifferentClientEncoding(t *testing.T) {
	// Exercise the reverse direction on a standard UTF-8 test server without
	// requiring permission to create databases. SET LOCAL ends at rollback.
	ctx := t.Context()
	db := getTestDBWithCleanup(t)
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	var server, client string
	require.NoError(t, tx.QueryRowContext(ctx, "SHOW server_encoding").Scan(&server))
	if server != "UTF8" {
		t.Skip("requires a UTF-8 database")
	}
	_, err = tx.ExecContext(ctx, "SET LOCAL client_encoding = 'WIN1252'")
	require.NoError(t, err)
	require.NoError(t, tx.QueryRowContext(ctx, "SHOW client_encoding").Scan(&client))
	require.Equal(t, "WIN1252", client)
	_, err = tx.ExecContext(ctx, "CREATE TEMP TABLE history (name text PRIMARY KEY, sha256 text NOT NULL)")
	require.NoError(t, err)

	// The euro sign (0x80) precedes é (0xe9) in the client encoding.
	// ORDER BY name COLLATE "C" would instead put é first.
	files := []adapters.MigrationFile{
		{Name: "001_\x80.sql", SQL: "SELECT 1"},
		{Name: "001_\xe9.sql", SQL: "SELECT 2"},
	}
	for _, file := range files {
		_, err = tx.ExecContext(ctx, "INSERT INTO history VALUES ($1, $2)", file.Name, migrationChecksum(file))
		require.NoError(t, err)
	}
	applied, err := checkMigrationJournal(ctx, tx, "pg_temp.history", files)
	require.NoError(t, err)
	require.Equal(t, len(files), applied)
}

func TestMigrationBatch_AdoptsJournalAndDetectsDrift(t *testing.T) {
	ctx := t.Context()
	a := newMigrationBatchAdapter(t)
	applied := adapters.MigrationFile{Name: "001.sql", SQL: "SELECT 1 / 0;\r\n"}
	pending := adapters.MigrationFile{Name: "002.sql", SQL: "SELECT 2"}
	batch := migrationBatch(applied, pending)
	batch.Journal = "DeploymentHistory"
	journal := quoteQualifiedTable(a.schema, batch.Journal)
	_, err := a.db.ExecContext(ctx, "CREATE SCHEMA "+a.schemaQ+"; CREATE TABLE "+journal+` (
		name text PRIMARY KEY, sha256 text NOT NULL, applied_at timestamptz NOT NULL DEFAULT now())`)
	require.NoError(t, err)
	recorded := fmt.Sprintf("%x", sha256.Sum256([]byte(applied.SQL)))
	_, err = a.db.ExecContext(ctx, "INSERT INTO "+journal+" (name, sha256) VALUES ($1, $2)", applied.Name, recorded)
	require.NoError(t, err)

	var verified []string
	batch.Verify = func(_ context.Context, _ adapters.MigrationQuerier, name string) error {
		verified = append(verified, name)
		return nil
	}
	batch.Files[0].SQL = strings.ReplaceAll(applied.SQL, "\r\n", "\n")
	err = a.ApplyMigrationBatch(ctx, batch)
	var checksum *adapters.MigrationChecksumError
	require.ErrorAs(t, err, &checksum)
	require.ErrorIs(t, err, adapters.ErrMigrationHistory)
	require.Equal(t, applied.Name, checksum.Name)
	require.Equal(t, recorded, checksum.Recorded)
	require.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte(batch.Files[0].SQL))), checksum.Computed)
	batch.Files[0].SQL = ""
	require.ErrorAs(t, a.ApplyMigrationBatch(ctx, batch), &checksum)
	require.Empty(t, verified)

	batch.Files[0] = applied
	batch.Files[1].SQL = "-- no statements"
	require.ErrorContains(t, a.ApplyMigrationBatch(ctx, batch), "contains no SQL")
	batch.Files[1] = pending
	require.NoError(t, a.ApplyMigrationBatch(ctx, batch))
	require.Equal(t, []string{pending.Name}, verified)
	batch.Files = []adapters.MigrationFile{pending}
	require.ErrorIs(t, a.ApplyMigrationBatch(ctx, batch), adapters.ErrMigrationHistory)
	batch.Files = []adapters.MigrationFile{applied, {Name: "001b.sql", SQL: "SELECT 3"}, pending}
	require.ErrorIs(t, a.ApplyMigrationBatch(ctx, batch), adapters.ErrMigrationHistory)
	require.Equal(t, []string{pending.Name}, verified)
}

func TestMigrationBatch_RollbackAndRetry(t *testing.T) {
	ctx := t.Context()
	a := newMigrationBatchAdapter(t)
	items := quoteQualifiedTable(a.schema, "items")
	journal := quoteQualifiedTable(a.schema, "schema_migrations")
	batch := migrationBatch(adapters.MigrationFile{Name: "001", SQL: "SELECT 1"})
	require.NoError(t, a.ApplyMigrationBatch(ctx, batch))
	batch.Files = append(batch.Files,
		adapters.MigrationFile{Name: "002", SQL: "CREATE TABLE " + items + " (qty int)"},
		adapters.MigrationFile{Name: "003", SQL: "INSERT INTO " + items + " VALUES (7)"},
	)
	failure := errors.New("unexpected quantity")
	expected := 8
	batch.Verify = func(ctx context.Context, tx adapters.MigrationQuerier, name string) error {
		if name == "003" {
			var qty int
			if err := tx.QueryRowContext(ctx, "SELECT qty FROM "+items).Scan(&qty); err != nil {
				return err
			}
			if qty != expected {
				return failure
			}
		}
		return nil
	}
	check := func(exists bool, count int) {
		t.Helper()
		var present bool
		var n int
		err := a.db.QueryRowContext(ctx, "SELECT to_regclass($1) IS NOT NULL, count(*) FROM "+journal, items).Scan(&present, &n)
		require.NoError(t, err)
		require.Equal(t, exists, present)
		require.Equal(t, count, n)
	}
	require.ErrorIs(t, a.ApplyMigrationBatch(ctx, batch), failure)
	check(false, 1)
	expected = 7
	require.NoError(t, a.ApplyMigrationBatch(ctx, batch))
	check(true, 3)
}

func TestMigrationBatch_RequiresJournalInsert(t *testing.T) {
	ctx := t.Context()
	a := newMigrationBatchAdapter(t)
	items := quoteQualifiedTable(a.schema, "items")
	batch := migrationBatch(adapters.MigrationFile{Name: "001", SQL: "SELECT 1"})
	require.NoError(t, a.ApplyMigrationBatch(ctx, batch))
	_, err := a.db.ExecContext(ctx, `CREATE FUNCTION `+a.schemaQ+`.rewrite()
		RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN NEW.sha256 := 'other'; RETURN NEW; END $$;
		CREATE TRIGGER rewrite BEFORE INSERT ON `+a.schemaQ+`.schema_migrations
		FOR EACH ROW EXECUTE FUNCTION `+a.schemaQ+`.rewrite()`)
	require.NoError(t, err)
	batch.Files = append(batch.Files, adapters.MigrationFile{Name: "002", SQL: "CREATE TABLE " + items + " (qty int)"})
	require.ErrorIs(t, a.ApplyMigrationBatch(ctx, batch), adapters.ErrMigrationHistory)
	var absent bool
	require.NoError(t, a.db.QueryRowContext(ctx, "SELECT to_regclass($1) IS NULL", items).Scan(&absent))
	require.True(t, absent)
}

func TestMigrationBatch_RechecksHistoryAfterTriggers(t *testing.T) {
	for _, tc := range []struct{ name, trigger, timing, mutation string }{
		{"delete pending entry", "TRIGGER", "", "DELETE FROM %s WHERE name = NEW.name"},
		{"deferred change to earlier checksum", "CONSTRAINT TRIGGER", "DEFERRABLE INITIALLY DEFERRED", "UPDATE %s SET sha256 = 'replaced' WHERE name = '001'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			a := newMigrationBatchAdapter(t)
			journal := quoteQualifiedTable(a.schema, "schema_migrations")
			items := quoteQualifiedTable(a.schema, "items")
			batch := migrationBatch(adapters.MigrationFile{Name: "001", SQL: "SELECT 1"})
			require.NoError(t, a.ApplyMigrationBatch(ctx, batch))
			_, err := a.db.ExecContext(ctx, fmt.Sprintf(`
				CREATE FUNCTION %s.rewrite() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN %s; RETURN NULL; END $$;
				CREATE %s rewrite AFTER INSERT ON %s %s
				FOR EACH ROW EXECUTE FUNCTION %s.rewrite()`,
				a.schemaQ, fmt.Sprintf(tc.mutation, journal), tc.trigger, journal, tc.timing, a.schemaQ))
			require.NoError(t, err)
			batch.Files = append(batch.Files, adapters.MigrationFile{Name: "002", SQL: "CREATE TABLE " + items + " (qty int)"})
			require.ErrorIs(t, a.ApplyMigrationBatch(ctx, batch), adapters.ErrMigrationHistory)
			var absent bool
			var digest string
			err = a.db.QueryRowContext(ctx, "SELECT to_regclass($1) IS NULL, sha256 FROM "+journal+" WHERE name = '001'", items).Scan(&absent, &digest)
			require.NoError(t, err)
			require.True(t, absent)
			require.Equal(t, migrationChecksum(batch.Files[0]), digest)
			_, err = a.db.ExecContext(ctx, "DROP TRIGGER rewrite ON "+journal)
			require.NoError(t, err)
			require.NoError(t, a.ApplyMigrationBatch(ctx, batch))
		})
	}
}

func TestMigrationBatch_ScriptAndCommitFailures(t *testing.T) {
	ctx := t.Context()
	a := newMigrationBatchAdapter(t)
	items := quoteQualifiedTable(a.schema, "items")
	for _, tc := range []struct{ name, script, code string }{
		{"transaction control", "COMMIT", "0A000"},
		{"execution error", "SELECT 1 / 0", "22012"},
		{"deferred constraint", "INSERT INTO " + items + " VALUES (1, 2)", "23503"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			batch := migrationBatch(
				adapters.MigrationFile{Name: "001", SQL: "CREATE TABLE " + items + " (id int PRIMARY KEY, parent int REFERENCES " + items + " DEFERRABLE INITIALLY DEFERRED)"},
				adapters.MigrationFile{Name: "002", SQL: tc.script},
			)
			err := a.ApplyMigrationBatch(ctx, batch)
			require.Equal(t, tc.code, pgErrorCode(err), "%v", err)
			var absent bool
			require.NoError(t, a.db.QueryRowContext(ctx, "SELECT to_regnamespace($1) IS NULL", a.schema).Scan(&absent))
			require.True(t, absent)
		})
	}
}

// waitForMigrationLock observes the actual waiter on the one-bigint advisory
// key before canceling it or allowing the holder to commit.
func waitForMigrationLock(t *testing.T, a *PostgresAdapter, key int64) {
	t.Helper()
	require.Eventually(t, func() bool {
		var waiting bool
		err := a.db.QueryRowContext(t.Context(), `SELECT EXISTS (
			SELECT FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
			AND objsubid = 1 AND (classid::bigint << 32 | objid::bigint) = $1
		)`, key).Scan(&waiting)
		return err == nil && waiting
	}, 3*time.Second, 10*time.Millisecond)
}

func TestMigrationBatch_BootLock(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	admin := newMigrationBatchAdapter(t)
	boot := newTestAdapter(t, getTestDBWithCleanup(t), WithSchema(admin.schema))
	batch := migrationBatch(adapters.MigrationFile{Name: "001", SQL: "SELECT 1"})
	bootErr := errors.New("startup failed")
	err := boot.WithMigrationLock(ctx, batch.Lock, func(ctx context.Context) error {
		// Independent code using the original bigint key must contend too.
		var acquired bool
		err := admin.db.QueryRowContext(ctx, "SELECT pg_try_advisory_xact_lock($1)", batch.Lock.Key).Scan(&acquired)
		require.NoError(t, err)
		require.False(t, acquired)

		short := batch
		short.Lock.Timeout = 100 * time.Millisecond
		start := time.Now()
		err = admin.ApplyMigrationBatch(ctx, short)
		require.Equal(t, "55P03", pgErrorCode(err), "%v", err)
		require.Less(t, time.Since(start), 3*time.Second)

		waitCtx, stop := context.WithCancel(ctx)
		defer stop()
		done := make(chan error, 1)
		go func() { done <- admin.ApplyMigrationBatch(waitCtx, batch) }()
		waitForMigrationLock(t, boot, batch.Lock.Key)
		stop()
		require.ErrorIs(t, <-done, context.Canceled)
		var absent bool
		err = admin.db.QueryRowContext(ctx, "SELECT to_regnamespace($1) IS NULL", admin.schema).Scan(&absent)
		require.NoError(t, err)
		require.True(t, absent)
		return bootErr
	})
	require.ErrorIs(t, err, bootErr)
	require.NoError(t, admin.ApplyMigrationBatch(ctx, batch))
	require.NoError(t, boot.WithMigrationLock(ctx, batch.Lock, func(context.Context) error { return nil }))
}

func TestMigrationBatch_CanceledBootRetainsLockDuringCleanup(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	admin := newMigrationBatchAdapter(t)
	boot := newTestAdapter(t, getTestDBWithCleanup(t), WithSchema(admin.schema))
	batch := migrationBatch(adapters.MigrationFile{Name: "001", SQL: "SELECT 1"})
	bootCtx, stop := context.WithCancel(ctx)
	defer stop()
	err := boot.WithMigrationLock(bootCtx, batch.Lock, func(callback context.Context) error {
		stop()
		<-callback.Done()
		// During cleanup an independent runner must still hit its lock limit.
		short := batch
		short.Lock.Timeout = 100 * time.Millisecond
		err := admin.ApplyMigrationBatch(ctx, short)
		require.Equal(t, "55P03", pgErrorCode(err), "%v", err)
		return nil
	})
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, admin.ApplyMigrationBatch(ctx, batch))
}

func TestMigrationBatch_BootLockAcquisitionIsCancelable(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	admin := newMigrationBatchAdapter(t)
	boot := newTestAdapter(t, getTestDBWithCleanup(t), WithSchema(admin.schema))
	lock := migrationBatch().Lock
	err := admin.WithMigrationLock(ctx, lock, func(ctx context.Context) error {
		wait, stop := context.WithCancel(ctx)
		defer stop()
		done := make(chan error, 1)
		go func() {
			done <- boot.WithMigrationLock(wait, lock, func(context.Context) error {
				t.Error("canceled waiter ran its callback")
				return nil
			})
		}()
		waitForMigrationLock(t, admin, lock.Key)
		stop()
		require.ErrorIs(t, <-done, context.Canceled)
		return nil
	})
	require.NoError(t, err)
}

func TestMigrationBatch_ConcurrentRunners(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	first := newMigrationBatchAdapter(t)
	second := newTestAdapter(t, getTestDBWithCleanup(t), WithSchema(first.schema))
	batch := migrationBatch(adapters.MigrationFile{Name: "001", SQL: "CREATE TABLE " + first.schemaQ + ".items (qty int)"})
	other := batch
	other.Verify = func(context.Context, adapters.MigrationQuerier, string) error {
		return errors.New("second runner executed an already recorded migration")
	}
	done := make(chan error, 1)
	batch.Verify = func(context.Context, adapters.MigrationQuerier, string) error {
		go func() { done <- second.ApplyMigrationBatch(ctx, other) }()
		waitForMigrationLock(t, first, batch.Lock.Key)
		return nil
	}
	require.NoError(t, first.ApplyMigrationBatch(ctx, batch))
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
