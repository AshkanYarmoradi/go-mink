# Transactional writes and advisory locks

PostgreSQL repositories support partial inserts, bounded projections and binary-key updates. These methods are additive. They use the repository's pool or the exact transaction passed to `WithTx`. Read committed gives each statement its own snapshot. The application owns isolation, commit, rollback, retries and external effects.

| Capability | PostgreSQL | Other adapters |
| --- | --- | --- |
| `InsertRows` and `InsertOneReturning` | One statement with optional source, conflict target and guard | Unavailable |
| `UpdateJoinedBytes` | Single-key `bytea` equality and guarded `UPDATE ... FROM ... RETURNING` | Unavailable |
| Session and transaction advisory locks | PostgreSQL bigint key space | Unavailable |
| Readiness and server time | Schema-independent statements | Unavailable |

## Create tables without modifying existing ones

`postgres.CreateTables` validates every definition and sends an ordered
`CREATE TABLE IF NOT EXISTS` script. PostgreSQL runs it atomically on a
pool. On a caller-owned transaction, the caller commits or rolls back.
Create the schema separately. Existing relations are left alone, even if
their shape differs. Use [schema inspection](./schema-inspection.md) to
verify requirements and [migrations](./verified-migrations.md) for upgrades.

```go
err := postgres.CreateTables(ctx, tx, postgres.TableDefinition{
    Schema: "catalog", Name: "revisions",
    PrimaryKey: []string{"item", "revision"},
    Unique: [][]string{{"external_id"}},
    Columns: []postgres.ColumnDefinition{
        {Name: "item", Type: postgres.TextType,
            References: &postgres.ColumnReference{Table: "items", Column: "id"}},
        {Name: "revision", Type: postgres.BigIntType, Default: 1},
        {Name: "external_id", Type: postgres.UUIDType},
        {Name: "state", Type: postgres.TextType, Default: "draft",
            OneOf: []string{"draft", "published"}},
        {Name: "payload", Type: postgres.ByteaType, Nullable: true,
            ByteLength: &postgres.ByteRange{Min: 1, Max: 65536}},
        {Name: "created_at", Type: postgres.TimestampTZType,
            Default: postgres.TransactionTime()},
    },
})
if err != nil {
    return err
}
```

Supply exact physical identifiers. References use the table's schema.
Columns are required by default. Byte limits are inclusive. Text defaults
and choice lists are escaped literals because PostgreSQL DDL cannot bind
parameters. Unsupported plans wrap `mink.ErrInvalidQuery`. Driver errors,
including concurrent catalog conflicts, retain their causes. Applications
can coordinate startup with a transaction advisory lock.

For legacy schema spellings, `postgres.WithSchemaSpelling` folds unquoted
ASCII letters to lowercase and preserves quoted case. Pass `repo.Schema()`
to the definition for the corresponding physical schema. An explicitly empty
spelling with `WithAutoMigrate(false)` uses the session's `search_path`, as
does a definition with an empty `Schema`. Use trusted search paths.

## Insert only selected fields

`InsertRows` accepts one or two proposals with the same mapped fields in the same order. Omit a field to use its database default. `mink.Set("Note", nil)` supplies SQL NULL for a nullable field. Explicit zero values remain zero. Insert values may include `postgres.TransactionTime()` or `postgres.WallTime()` for mapped `timestamptz` fields.

```go
n, err := documents.WithTx(tx).InsertRows(ctx, postgres.InsertPlan{
    Rows: [][]mink.Assignment{{
        mink.Set("ID", id), mink.Set("Payload", payload), mink.Set("Note", nil),
    }},
    Conflict: []string{"ID"},
})
if err != nil {
    return err
}
if n == 1 {
    return audit.WithTx(tx).Insert(ctx, event)
}
return nil
```

The caller commits only on success and rolls back on any error. A nonempty `Conflict` requires an enforced unique key with all its columns supplied. An empty `Update` gives real `DO NOTHING`. A proposal skipped by `DO NOTHING` contributes zero and does not update the row. A database trigger can still run before insertion. Without a conflict target, unique violations propagate. Unrelated constraints can still fail the statement. A two-row statement either succeeds as a unit or fails. PostgreSQL rejects updating the same target twice.

Use `InsertOneReturning` with exactly one proposal to receive the mapped row, including generated values. Missing sources, false or unknown guards and skipped conflicts return `(nil, nil)`. A standalone returning mutation uses a short transaction so a scan failure rolls it back. A caller-owned transaction stays under caller control, including on scan failure.

## Schedule two jobs from one record

Declare and enforce a single text or UUID primary key on the source, for example `Subject string` with tag `mink:"subject,pk"`. `Key` is bound as a value, including an empty string. `Where` qualifies that source alone. A missing or ineligible source produces no proposals.

```go
n, err := jobs.WithTx(tx).InsertRows(ctx, postgres.InsertPlan{
    From: preferences.As("p"), Key: subject,
    Where: postgres.Where("p.Enabled", mink.FilterOpEq, true),
    Rows: [][]mink.Assignment{
        {mink.Set("Subject", postgres.Column("p.Subject")), mink.Set("Kind", "first"),
            mink.Set("Due", postgres.Column("p.Started"))},
        {mink.Set("Subject", postgres.Column("p.Subject")), mink.Set("Kind", "later"),
            mink.Set("Due", postgres.Column("p.Started").Add(48*time.Hour))},
    },
    Conflict: []string{"Subject", "Kind"},
    Update: []mink.Assignment{
        mink.Set("Due", postgres.Column("excluded.Due")),
        mink.Set("State", "pending"), mink.Set("Lease", nil),
    },
    Guard: postgres.And(
        postgres.Where("target.State", mink.FilterOpNe, "completed"),
        postgres.Where("target.Due", mink.FilterOpNe, postgres.Column("excluded.Due"))),
})
```

The result counts inserted and updated rows, from zero to two. `target` is the locked conflicting row and `excluded` is the proposed row with defaults. `Guard` applies only to updates. Source and conflict expressions have separate alias scopes. Eligibility and timestamps come from the same statement. No extra row lock is taken on the source. If later operations require it to remain unchanged, lock it separately inside the same transaction.

`Column.Add` uses elapsed time, including negative durations. NULL propagates. Offsets must be whole microseconds with magnitude at most 2⁵³ microseconds. The two-row source projection supports bound literals mapped to text, UUID, timestamptz, numeric, boolean and bytea. Complex expressions and arbitrary SQL fragments are outside this API.

For compatibility with PostgreSQL fractional-second scheduling, use
`postgres.Column("p.Started").AddSeconds(delay)` instead of `Add`. This passes
`delay.Seconds()` to `make_interval`, preserving PostgreSQL rounding even for
sub-microsecond input. Both forms use elapsed time across daylight saving
changes. A 24-hour delay always spans 24 hours.

## Consume a binary key once

Declare a single `[]byte` primary key mapped to `bytea`. A nil key is invalid. An empty byte slice is a distinct, valid key. A missing row or rejected guard returns `(nil, nil)`.

```go
ticket, err := tickets.WithTx(tx).UpdateJoinedBytes(ctx, digest, postgres.JoinedUpdate{
    Alias: "t",
    Joins: []postgres.Join{{Table: accounts.As("a"), On: "t.Account"}},
    Where: postgres.And(
        postgres.Where("t.Purpose", mink.FilterOpEq, purpose),
        postgres.Where("t.Used", mink.FilterOpIsNull, nil),
        postgres.Where("t.Expires", mink.FilterOpGt, postgres.TransactionTime()),
        postgres.Where("a.Revoked", mink.FilterOpIsNull, nil)),
}, mink.Set("Used", postgres.TransactionTime()))
if err != nil {
    return err
}
if ticket == nil {
    return ErrUnavailable
}
return issueSession(ctx, tx, ticket.Account)
```

The caller must roll back if session creation fails. Equality at the deadline fails the strict greater-than test. Both timestamps use the transaction start, including after any wait. Only the ticket row is updated. Joined rows are read from the statement snapshot.

## Choose a lock lifetime

```go
key := postgres.HashTextExtended("invoice:"+id, 0)
if err := postgres.AdvisoryLockTx(ctx, tx, key); err != nil {
    return err
}
// Keep all protected operations inside tx until commit or rollback.
```

`AdvisoryLockTx` waits subject to context cancellation and server timeouts. `TryAdvisoryLockTx` returns `false, nil` on contention. `BigIntKey` preserves the supplied bigint, `HashText` sign-extends PostgreSQL's 32-bit hash, and `HashTextExtended` uses PostgreSQL's seeded 64-bit hash. All three share the bigint namespace. Keep the existing key derivation and namespace across deployments.

```go
lock, err := postgres.TrySessionLock(ctx, db, jobID)
if err != nil {
    return err
}
if lock == nil {
    return ErrBusy
}
defer func() {
    cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
    defer cancel()
    err = errors.Join(err, lock.Unlock(cleanup))
}()
return runJob(ctx)
```

Use a named `err` return for this cleanup pattern. A session lock pins one connection. Leave pool capacity for the protected work. A lost session releases its lock, so use application fencing where stale workers matter. Use a connection with session affinity throughout, including through any proxy. Cancellation of the acquisition context after success leaves the lock held. Unlock is idempotent. A failed or unconfirmed acquisition or release discards a potentially locked connection.

## Readiness, clock and errors

Use [`ServerReady`](./cli.md#go-api) when the only question is whether
the server accepts connections. It invokes `pg_isready`. Database creation
and dumps also live in the PostgreSQL package. Keep these operational
privileges separate from the permissions used by a read model.

Pass a bounded context to `postgres.CheckReady(ctx, db)` for a `SELECT 1` round trip before any schema exists. `postgres.ReadDatabaseTime(ctx, db)` reads a standalone PostgreSQL transaction timestamp in UTC. On failure it returns the zero time and an error. Abort time-sensitive work on error. Use `TransactionTime()` within a mutation for transaction-stable comparisons and `WallTime()` for a reading at expression evaluation.

Invalid fields, type mismatches and invalid plans fail before execution. Use `errors.Is(err, mink.ErrInvalidQuery)` to detect query validation errors and `errors.As` for driver causes. Roll back failed transactions before retrying. Retry the entire transaction only when safe.
