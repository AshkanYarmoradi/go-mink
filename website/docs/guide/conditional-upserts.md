---
title: Conditional upserts and keyed copies
---

# Conditional upserts and keyed copies

Use the PostgreSQL repository when an incoming row determines how to
change a stored row. These expressions extend [computed writes](./computed-writes.md)
on PostgreSQL. The in-memory adapter has no conflict relation or database
clock. Use the concrete PostgreSQL methods for these operations. Support for
`mink.ReturningUpserter[T]` alone establishes only the portable patch contract.

## Record each distinct change

Suppose `settings` has `subject text PRIMARY KEY`, `version bigint NOT NULL
DEFAULT 1` and a nullable `started timestamptz`. Its history table has a
primary key on `(subject, version)`. Create composite keys with explicit
migrations and use `postgres.WithAutoMigrate(false)`.

```go
type Setting struct {
    Subject string `mink:"subject,pk"`
    Enabled bool
    Version int64
    Started *time.Time `mink:"started,nullable"`
}

type Entry struct {
    Subject string `mink:"subject,pk"`
    Version int64  `mink:"version,pk"`
    Enabled bool
}

func save(ctx context.Context, tx *sql.Tx,
    settings *postgres.PostgresRepository[Setting],
    history *postgres.PostgresRepository[Entry],
    id string, enabled bool, now time.Time,
) error {
    var started *time.Time
    if enabled {
        started = &now
    }
    changed := postgres.Where("target.Enabled", postgres.IsDistinctFrom,
        postgres.Column("excluded.Enabled"))
    begins := postgres.And(changed,
        postgres.Where("excluded.Enabled", mink.FilterOpEq, true))
    saved, err := settings.WithTx(tx).UpsertReturning(ctx, mink.UpsertPatch{
        Conflict: []string{"Subject"},
        Insert: []mink.Assignment{
            mink.Set("Subject", id), mink.Set("Enabled", enabled),
            mink.Set("Started", started),
        },
        Update: []mink.Assignment{
            mink.Set("Enabled", postgres.Column("excluded.Enabled")),
            postgres.IncrementIf("Version", changed, 1),
            postgres.Case("Started", begins, postgres.Column("excluded.Started"),
                postgres.Column("target.Started")),
        },
    })
    if err != nil {
        return err
    }
    if saved == nil {
        return fmt.Errorf("setting suppressed")
    }
    _, err = history.WithTx(tx).InsertIfAbsent(ctx, &Entry{
        Subject: saved.Subject, Version: saved.Version, Enabled: saved.Enabled,
    })
    return err
}
```

`InsertIfAbsent` targets all explicitly tagged primary key columns together.
A replay returns `false, nil` for that key. Other unique violations propagate.
Ordinary ID-based methods still require one key. The runnable
`TestConditionalUpsertLifecycle` also schedules dependent rows from the
returned timestamp and protects terminal states with a guard.

## What a conflict sees

- All expressions read the same original `target` row under the conflict
  lock. Assignments do not see earlier assignments. `excluded` is the
  proposed insert row including defaults and any effects of before-insert
  triggers. Omitted columns get database defaults or NULL on insert.
  An explicit nil for a nullable field requests NULL. Only fields in
  `Update` change on conflict. Use a plain Go string for a literal and
  `postgres.Column` for a qualified field.
- `IsDistinctFrom` treats two NULLs as equal. Ordinary comparisons with NULL
  are unknown. `Case` takes its alternate value on false or unknown.
  `IncrementIf` keeps the stored value in either case. On true it uses
  the signed ranges and overflow rules of `mink.Increment`. Adding to NULL
  returns NULL. All fields and both branches are checked before execution.
- `UpsertReturning` accepts the usual optional `mink.Predicate` guard.
  For a comparison involving both rows or a PostgreSQL clock, use
  `UpsertWhen(ctx, patch, guard)` with `patch.Guard` unset. A guard only
  applies on conflict. A missing result means a suppressed mutation.
  Neither operation automatically retries.

## Preserve a deadline

The following conflict patch can renew access to a still-valid session
without moving its original expiry. Supply literal insert values for the
unique digest, owner and deadline in `patch`.

```go
patch.Update = []mink.Assignment{
    mink.Set("Expires", postgres.Column("target.Expires")),
}
session, err := sessions.WithTx(tx).UpsertWhen(ctx, patch, postgres.And(
    postgres.Where("target.Owner", mink.FilterOpEq, postgres.Column("excluded.Owner")),
    postgres.Where("target.Expires", mink.FilterOpGt, postgres.WallTime()),
))
```

`WallTime()` reads the server clock during evaluation. `TransactionTime()`
is fixed at transaction start. Equality fails the strict expiry guard above.
Both expressions require timestamp-with-time-zone mappings. Use `.Add(d)`
for an elapsed offset in whole microseconds, up to 2^53 microseconds in
either direction. The comparison and update execute in one statement.

## Copy one historical value

Use `FromKey` in an [UpdateJoined](./relational-queries.md) assignment when
the source is selected by a supplied text or UUID key. The source must have
one explicitly tagged, database-enforced primary key. Use separate aliases
and the same pool. The following update changes the target only once.

```go
row, err := records.WithTx(tx).UpdateJoined(ctx, id, postgres.JoinedUpdate{
    Alias: "r", Where: postgres.Where("r.Finalized", mink.FilterOpEq, false),
}, mink.Set("Finalized", true),
   mink.Set("Snapshot", postgres.FromKey(versions.As("v"), versionID, "Payload")))
```

The scalar subquery reads the statement snapshot. An absent source or a
NULL source value assigns SQL NULL. A required destination rejects that
write with SQLSTATE `23502`. Multiple matches cause a cardinality error.
Omit optional assignments to preserve stored values.

## Ownership and failure

Standalone returning operations commit only after scanning the result.
With `WithTx`, use the same transaction for the write and its audit. Commit
after successful decoding and all dependent writes. Roll back on any error
including projection or scan errors. At read committed isolation a competing
upsert evaluates against the latest locked row. Retry the whole transaction
when appropriate at stronger isolation levels. Driver causes remain available
through `errors.As`. Invalid model references and expressions wrap
`mink.ErrInvalidQuery`. Keep external effects outside this transaction.
