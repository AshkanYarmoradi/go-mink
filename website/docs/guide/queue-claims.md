---
title: Queue claims and leases
sidebar_position: 13
---

# Queue claims and leases

Use the optional `mink.ClaimQueue[T]` interface when workers share a table.
The PostgreSQL repository and its `WithTx` wrapper implement it. The memory
repository has no row locks and does not provide this capability.

## Claim a due job

Use a unique, immutable, nonempty string key. Map the token to nullable
`text` or `uuid` and the deadline to nullable `timestamptz`. PostgreSQL
generates a fresh token with `gen_random_uuid()` for each acquired row,
including on reclamation.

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
