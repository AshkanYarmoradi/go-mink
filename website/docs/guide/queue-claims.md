---
title: Queue claims and leases
sidebar_position: 13
---

# Queue claims and leases

Use the optional `mink.ClaimQueue[T]` interface when workers share a table.
The PostgreSQL repository and its `WithTx` wrapper implement it. The memory
repository has no row locks and does not provide this capability.

## Claim a due job

Use a unique, immutable, nonempty string key. Both claim paths skip rows
with empty keys before applying the batch limit. PostgreSQL `uuid` keys
can also map to Go strings. Map the token to nullable `text` or `uuid`.
PostgreSQL generates a fresh token with `gen_random_uuid()` for each
acquired row, including on reclamation.

Map the deadline to nullable `timestamptz` or `timestamp with time zone`
with default precision or explicit precision 6. The adapter rejects
`date`, timestamps without a time zone and lower precision mappings before
execution. For externally managed tables, keep the actual column type
consistent with the model so that deadlines retain microsecond precision.

```go
type Job struct {
    ID      string `mink:"id,pk"`
    State   string
    Version int64
    DueAt   time.Time
    Token   *string    `mink:"lease_token,nullable"`
    Until   *time.Time `mink:"lease_until,nullable"`
}

var leaseFields = mink.LeaseFields{Token: "Token", Until: "Until"}

func claimDue(ctx context.Context, queue mink.ClaimQueue[Job], now time.Time) ([]*Job, error) {
    return queue.Claim(ctx, mink.ClaimOptions{
        Eligible: mink.And(
            mink.Where("State", mink.FilterOpEq, "pending"),
            mink.Where("DueAt", mink.FilterOpLte, now),
        ),
        OrderBy:  []mink.OrderBy{{Field: "DueAt"}, {Field: "ID"}},
        Limit:    1,
        Lease:    leaseFields,
        Now:      now,
        Duration: 3 * time.Minute,
    })
}
```

One statement selects candidates, locks only queue rows with
`FOR UPDATE OF q SKIP LOCKED`, writes leases and returns the persisted
models in selection order. The order must end in the repository key to
break ties. Locked candidates are skipped, so a worker can receive a
later job or an empty result without an error. The limit must be positive.
Treat this as a work queue, never as proof that no eligible rows exist.
PostgreSQL still acquires table-level locks, so set a deadline even with
`SKIP LOCKED`. [PostgreSQL locking clauses](https://www.postgresql.org/docs/17/sql-select.html#SQL-FOR-UPDATE-SHARE)

Use a consistent application clock across workers. Supply a fresh `Now`
for each operation. The adapter truncates it to microseconds and accepts
positive durations in whole microseconds. A missing deadline or one at or
before `Now` permits a claim. A lease is active only while `Until > Now`.
Time spent waiting for a transaction to commit consumes part of the lease.

## Finish only the observed version

After the claim commits, recheck any application-specific eligibility
before dispatch. Use a stable idempotency key such as job ID and version
for an external effect. A retry of that effect can have a different lease
token. After success, guard the acknowledgement with the observed version.

```go
func acknowledge(ctx context.Context, queue mink.ClaimQueue[Job], job *Job, now time.Time) (bool, error) {
    lease := mink.Lease{
        Fields: leaseFields, ID: job.ID, Token: *job.Token, Now: now,
    }
    return queue.CompleteClaim(ctx, lease,
        mink.Where("Version", mink.FilterOpEq, job.Version),
        mink.Set("State", "done"),
    )
}
```

`CompleteClaim` applies a nonempty guarded patch and clears both lease
fields. `ReleaseClaim(ctx, lease)` clears just the lease. To extend work,
call `RenewClaim(ctx, lease, duration)` with a fresh clock reading. It
keeps the token and sets the deadline to `Now + duration` only if later
than the current deadline. All three require the same row ID, current
token and an active lease. A stale token, missing row, failed guard or
nonextending renewal leaves the row untouched and returns `false, nil`.

## Transactions and errors

The standalone claim commits after scanning every returned row. With
`repo.WithTx(tx)`, the caller owns commit, rollback and transaction retries.
Rollback on any error, including a result decoding error. Use PostgreSQL
read committed isolation for independent workers. Stronger isolation
can require retrying the whole transaction.

Invalid options wrap `mink.ErrInvalidQuery` before execution. Execution
errors preserve their causes. On a cancellation or a lost commit response,
avoid dispatching work without a confirmed commit. An unacknowledged
lease becomes available again at expiry.

## Claim with related data

`postgres.ClaimJoined[Result]` uses the same [typed relations](./relational-queries.md)
as `postgres.Select`. Supply a nonempty eligibility condition, a positive limit
and an order over the queue ending in its unique key. Return at least that key
and the token. Name the lease fields and the destination version on the queue.
The optional version pair copies a signed integer from the snapshot into a
compatible field. A nullable source such as `*int64` can populate an `int64`
destination. Rows with a NULL source version are skipped before the batch limit.
Omit both fields if the lease alone is sufficient.

```go
type Dispatch struct {
    ID, Token, Locale string
    Version           int64
}

jobs, err := postgres.ClaimJoined[Dispatch](ctx, postgres.ClaimQuery{
    SelectQuery: postgres.SelectQuery{
        From: messages.As("m"),
        Joins: []postgres.Join{{Table: preferences.As("p"), On: "m.UserID"}},
        Fields: map[string]string{
            "ID": "m.ID", "Token": "m.Token",
            "Locale": "p.Locale", "Version": "p.Version",
        },
        Where: postgres.And(
            postgres.Where("m.State", mink.FilterOpEq, "pending"),
            postgres.Where("m.DueAt", mink.FilterOpLte, now),
            postgres.Where("p.Consent", mink.FilterOpEq, true),
            postgres.Where("p.SyncedVersion", mink.FilterOpEq, postgres.Column("p.Version")),
        ),
        OrderBy: []mink.OrderBy{{Field: "m.DueAt"}, {Field: "m.ID"}},
        Limit: 1,
    },
    Lease: mink.LeaseFields{Token: "Token", Until: "Until"},
    Now: now, Duration: 3 * time.Minute,
    VersionFrom: "p.Version", VersionInto: "ConsentVersion",
})
```

In the locking selection, PostgreSQL locks only the queue alias with
`FOR UPDATE OF … SKIP LOCKED`. Each joined key must be unique. A missing
join partner removes a candidate. The result combines the persisted queue
fields with the related fields seen during that selection. Use
`messages.WithTx(tx).As("m")` for a caller-owned transaction.

An application that prioritizes preference changes can first claim from
preferences with `SyncedVersion < Version`, copying `Version` to
`SyncVersion`. If no change is available, claim messages. The two calls
have separate statement snapshots at read committed isolation. A new
preference change can arrive between calls. After commit, check current
consent, contact state, observed version, token and expiry again before
dispatch. A fresh read cannot make an external request atomic with that
check. Use [a joined update](./relational-queries.md#decide-and-update-in-one-statement)
to check eligibility and move the row out of pending in one statement.
Use application-level idempotency for external effects.

The runnable fixtures in `adapters/postgres/claim_joined_test.go` also
filter on a live contact, a delivery window and an accepted earlier message,
and exercise revocation, expired work and a guarded acknowledgement.
