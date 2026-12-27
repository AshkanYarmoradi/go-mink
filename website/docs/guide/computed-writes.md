---
title: Atomic computed writes
sidebar_position: 12
---

# Atomic computed writes

Use `mink.Increment` and `mink.Maximum` with `UpdateWhere`, `UpdateIf`,
`UpdateMany` or `UpdateReturning`. The guard and every assignment read the
same pre-update row. A field can occur once and can reference only itself.
`Set` writes a literal and `SetIfNull` fills an absent value. Use exported
field names or mapped columns. Unknown, duplicate and protected fields,
invalid operands and unsupported expressions wrap `mink.ErrInvalidQuery`.

## A guarded acknowledgement

Suppose a row has a current revision, a completed revision and a nullable
lease. Match the observed revision and token so a late reply leaves a newer
row untouched. For time-limited leases use `CompleteClaim` to check expiry too.

```go
row, err := repo.UpdateReturning(ctx, id, mink.And(
    mink.Where("Revision", mink.FilterOpEq, observed),
    mink.Where("Token", mink.FilterOpEq, token),
), mink.Maximum("Completed", observed),
    mink.Set("Token", nil), mink.Set("Until", nil))
if err != nil {
    return err
}
if row == nil {
    return nil // Stale acknowledgement or missing row.
}
log.Printf("completed through %d", row.Completed)
```

The optional `mink.ReturningUpdater[T]` returns the model as written, even
for an accepted no-op. A missing row, failed guard or suppressed update
returns `nil, nil`. PostgreSQL reads `RETURNING` in the same statement.
The memory adapter takes a snapshot under its write lock. Treat nested
references in the snapshot as read-only.

Some applications retain the last token to resolve repeated acknowledgements
until another worker claims the row. For that policy, guard on the token and
the current revision, advance only through the revision the worker saw, and
clear the deadline alone.

```go
applied, err := repo.UpdateWhere(ctx, id, mink.And(
    mink.Where("Token", mink.FilterOpEq, token),
    mink.Where("Revision", mink.FilterOpGte, observed),
), mink.Maximum("Completed", observed), mink.Set("Until", nil))
```

An acknowledgement of revision 4 while revision 5 is current leaves 5
pending. A replaced token cannot clear another worker's lease. This policy
accepts a matching token even after expiry. Use the
[active lease fence](./queue-claims.md) when expiry must invalidate it.

## Integer semantics

Integer math is exact. Use signed `int16`, `int32` or `int64` backed by
`smallint`, `integer` or `bigint` respectively. The default `int` mapping
uses the 32-bit range. Pointers support NULL. Incrementing NULL leaves
it NULL and taking the maximum of NULL and a value stores the value.
Custom SQL type tags must match the integer width. On externally managed
tables, ensure the actual database types match the model.
Operands must fit the column. Result overflow fails the entire operation,
including a bulk patch. PostgreSQL reports SQLSTATE `22003`.

## A daily counter with two key columns

For an existing table with a primary key on `(day, key_hash)`, disable
automatic migration. The explicit conflict target also works with a matching
unique index. ID-based operations on this model return `mink.ErrInvalidQuery`
before SQL execution because neither component identifies a row alone.

```go
type Counter struct {
    Day     time.Time `mink:"day,pk,type=date"`
    KeyHash string    `mink:"key_hash,pk"`
    Count   int32     `mink:"n"`
}

repo, err := postgres.NewPostgresRepository[Counter](db,
    postgres.WithTableName("counters"), postgres.WithAutoMigrate(false))
if err != nil {
    return err
}
counter, err := repo.UpsertReturning(ctx, mink.UpsertPatch{
    Conflict: []string{"Day", "KeyHash"},
    Insert: []mink.Assignment{
        mink.Set("Day", day), mink.Set("KeyHash", hash), mink.Set("Count", 1),
    },
    Update: []mink.Assignment{mink.Increment("Count", 1)},
})
if err != nil {
    return err
}
if counter != nil {
    log.Printf("count for this request: %d", counter.Count)
}
```

`mink.ReturningUpserter[T]` is available on PostgreSQL. Supply every conflict
field once with a non-NULL literal. Omitted insert columns keep database
defaults. On conflict only the update assignments run. A non-nil `Guard`
checks the existing row on that path alone. A false guard or suppressing
trigger returns `nil, nil`. Other unique or check violations remain errors.

## Transactions and adapters

Standalone returning writes start a transaction and commit after scanning.
With `repo.WithTx(tx)` the caller owns commit, rollback and retries. Roll back
on any error, including a decoding error. At PostgreSQL READ COMMITTED a
conflicting writer waits and evaluates the update on the current locked row.
Higher isolation can require retrying the transaction. Driver causes remain
available via `errors.As`, including constraint and serialization errors.
An interrupted commit can have an unknown outcome. Reconcile before retrying
a non-idempotent increment.

The in-memory repository supports the computed patches and `UpdateReturning`
within one process. It has no SQL defaults, composite conflict targets or
caller-owned transactions. Existing repository interfaces are unchanged.
Adapters can use `mink.PreparePredicateUpdate` and `mink.PrepareUpsert` to
normalize requests, then handle `mink.IntegerExpression` explicitly. Run
`readmodeltest.AssertComputedUpdates` on an empty test repository.
