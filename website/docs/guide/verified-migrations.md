---
title: Verified migration batches
---

# Verified migration batches

Use `adapters.TransactionalDDL` when startup and deployment must coordinate
schema changes. PostgreSQL implements this optional capability. The memory
adapter has no transactional DDL. Keep using the existing single-file API and
CLI for their own `migrations` history. They do not participate in this lock or
checksum journal.

Keep this capability separate from ordinary event storage.
`MigrationQuerier.QueryRowContext` returns a `*sql.Row`, and the caller
supplies SQL for the target engine. Verification code therefore depends
on `database/sql` and that dialect. A backend must prove rollback of
earlier DDL and journal updates when a later verification fails. MySQL
8.4 implicitly ends the current transaction for DDL, so its atomic DDL
cannot satisfy this batch contract. [MySQL atomic DDL](https://dev.mysql.com/doc/refman/8.4/en/atomic-ddl.html)

## Apply embedded files

Suppose `migrations/001_items.sql` creates a table and
`migrations/002_items_index.sql` adds an index.

```sql
-- migrations/001_items.sql
CREATE TABLE catalog.items (id bigint PRIMARY KEY, label text NOT NULL);

-- migrations/002_items_index.sql
CREATE INDEX items_label ON catalog.items (label);
```

Supply the complete set of files, including those already applied. Names
must be unique and strictly increasing in byte order in the client encoding.
Use UTF-8 clients consistently across deployments. Zero-padded prefixes
keep that order stable. Use the original file names as journal keys and
convert each file directly to a string. Every byte, including a final newline,
contributes to its lowercase hexadecimal SHA-256 digest.

```go
package deploy

import (
    "context"
    "database/sql"
    "embed"
    "fmt"
    "io/fs"
    "path"
    "time"

    "go-mink.dev/adapters"
    "go-mink.dev/adapters/postgres"
)

//go:embed migrations/*.sql
var source embed.FS

var schemaLock = adapters.MigrationLock{Key: 2026100601, Timeout: 120 * time.Second}

func Apply(ctx context.Context, db *sql.DB) error {
    runner, err := postgres.NewAdapterWithDB(db, postgres.WithSchema("catalog"))
    if err != nil {
        return err
    }
    names, err := fs.Glob(source, "migrations/*.sql")
    if err != nil {
        return err
    }
    batch := adapters.MigrationBatch{
        Lock: schemaLock, Journal: "schema_migrations", Verify: verify,
    }
    for _, name := range names {
        data, err := source.ReadFile(name)
        if err != nil {
            return err
        }
        batch.Files = append(batch.Files, adapters.MigrationFile{
            Name: path.Base(name), SQL: string(data),
        })
    }
    return runner.ApplyMigrationBatch(ctx, batch)
}

func verify(ctx context.Context, tx adapters.MigrationQuerier, name string) error {
    object := map[string]string{
        "001_items.sql": "catalog.items",
        "002_items_index.sql": "catalog.items_label",
    }[name]
    if object == "" {
        return fmt.Errorf("missing verifier for %q", name)
    }
    var exists bool
    if err := tx.QueryRowContext(ctx,
        "SELECT to_regclass($1) IS NOT NULL", object).Scan(&exists); err != nil {
        return err
    }
    if !exists {
        return fmt.Errorf("missing object %q", object)
    }
    return nil
}
```

`WithSchema` selects the journal schema. It does not set the search path for
scripts. Qualify objects in the SQL. `Journal` is a single identifier and
defaults to `schema_migrations`. To adopt an existing journal, supply its
schema, table name, advisory key and original files. The expected columns
are `name text PRIMARY KEY`, `sha256 text NOT NULL` and
`applied_at timestamptz NOT NULL DEFAULT now()`. No event store setup is
required.

## Serialize application startup

Use the same database and advisory key in every cooperating process. A
dedicated pool for the lock lets the initializer use even a single-connection
application pool. Keep the two pools open for the duration of the call.

```go
func Boot(ctx context.Context, lockPool *sql.DB, initialize func(context.Context) error) error {
    runner, err := postgres.NewAdapterWithDB(lockPool)
    if err != nil {
        return err
    }
    return runner.WithMigrationLock(ctx, schemaLock, initialize)
}
```

The callback runs while the adapter holds a transaction-scoped advisory lock.
Work on other connections commits independently. Cancelling the caller's
context interrupts a wait for the lock. Once startup begins, the callback
receives cancellation and retains the lock until it returns, including during
cleanup. Keep cleanup bounded. Calling `ApplyMigrationBatch` inside it would
wait on the same lock from a different transaction.

The lock connection is idle in a transaction while the callback uses the
application pool. Configure `idle_in_transaction_session_timeout` on the lock
pool to exceed the longest startup and cleanup time. On PostgreSQL 17 and
later, `transaction_timeout` must also cover lock acquisition, startup and
cleanup. A value of zero disables the corresponding timeout. The adapter
leaves these server settings unchanged. A disconnected session releases its
lock immediately, even if work on another connection is still running.

## Transaction and error behavior

- The adapter owns one read-committed transaction. It acquires the lock before
  reading the journal, so a waiting runner sees a previous runner's commit.
  `Timeout` sets the local PostgreSQL lock timeout in whole milliseconds from
  1 through 2147483647. It also bounds each subsequent DDL lock wait. Set a
  context deadline to cover pool acquisition and the whole run.
- The journal must match a prefix of the files. A removed file, a gap or
  checksum drift matches `errors.Is(err, adapters.ErrMigrationHistory)`.
  Use `errors.As` with `*adapters.MigrationChecksumError` to inspect `Name`,
  `Recorded` and `Computed`. Restore the original bytes and append a new
  migration for changes.
- Each pending file runs once, followed by its required verifier and journal
  insert on the same connection. The verifier may issue trusted read queries
  through `MigrationQuerier` only during this callback. Avoid external effects.
  Before committing new entries the runner fires deferred constraints and
  rechecks the complete journal. A trigger that removes or rewrites history
  causes the batch to roll back.
  A successful rerun with matching history returns `nil` without executing
  scripts or verifiers.
- Use trusted scripts that support transactional execution. PostgreSQL rejects
  transaction control and operations such as `CREATE INDEX CONCURRENTLY` in
  this path. A script, verification or journal failure rolls back the pending
  batch. Commit errors propagate. If a connection fails during commit, rerun
  with the same files to reconcile against the journal.
- Errors preserve verifier, context and driver causes. PostgreSQL reports
  lock timeout as SQLSTATE `55P03`. Both commit and rollback release the lock.
