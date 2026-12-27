---
title: Ordered queue patches
---

# Ordered queue patches

Use `postgres.ClaimRows[Result]` to change a bounded group of eligible rows
before doing work outside PostgreSQL. Supply a typed patch, a database-timed
lease, or both. Use [Claim or ClaimJoined](./queue-claims.md) for existing
single-key leases driven by an application clock.

## Lease one job per call

Suppose a queue has `PRIMARY KEY (user_id, kind)` and the joined table has
`PRIMARY KEY (user_id)`. Create the composite key in an explicit migration
and open that repository with `postgres.WithAutoMigrate(false)`. Use a
single `*sql.DB` for both repositories.

```go
type Job struct {
    UserID     string     `mink:"user_id,pk"`
    Kind       string     `mink:"kind,pk"`
    DueAt      time.Time
    Token      *string    `mink:"lease,nullable,type=uuid"`
    Until      *time.Time `mink:"lease_until,nullable"`
    AcceptedAt *time.Time `mink:",nullable"`
}

type Preference struct {
    UserID    string `mink:"user_id,pk"`
    Locale    string
    RevokedAt *time.Time `mink:",nullable"`
}

type Delivery struct { UserID, Kind, Token, Locale string }

func claim(ctx context.Context, jobs *postgres.PostgresRepository[Job],
    prefs *postgres.PostgresRepository[Preference], user string,
) ([]Delivery, error) {
    return postgres.ClaimRows[Delivery](ctx, postgres.RowClaim{
        SelectQuery: postgres.SelectQuery{
            From: jobs.As("j"),
            Joins: []postgres.Join{{Table: prefs.As("p"), On: "j.UserID"}},
            Fields: map[string]string{
                "UserID": "j.UserID", "Kind": "j.Kind",
                "Token": "j.Token", "Locale": "p.Locale",
            },
            Where: postgres.And(
                postgres.Where("j.UserID", mink.FilterOpEq, user),
                postgres.Where("p.RevokedAt", mink.FilterOpIsNull, nil),
                postgres.Where("j.AcceptedAt", mink.FilterOpIsNull, nil),
                postgres.Where("j.DueAt", mink.FilterOpLte, postgres.TransactionTime()),
            ),
            OrderBy: []mink.OrderBy{{Field: "j.DueAt"}, {Field: "j.Kind"}},
            Limit: 1,
        },
        Lease: mink.LeaseFields{Token: "Token", Until: "Until"},
        Duration: 3 * time.Minute,
    })
}
```

An empty result means this statement claimed no work. Another worker
may be holding a lock on every eligible row. Both `NULL` deadlines
and those at or before transaction start permit a fresh UUID token. The
deadline is transaction start plus the duration in whole microseconds.
In a long transaction the deadline can pass before commit. Use a short
transaction and recheck mutable eligibility before external effects.

`TransactionTime()` stays fixed until commit. `WallTime()` reads the server
clock at evaluation and can change within a statement. Both work in
timestamp comparisons and queue assignments, including offsets via
`.Add(duration)`. Lease availability and issuance always use transaction time.

## Choose an acknowledgement policy

An application that accepts late acknowledgements can keep the token and
guard only on its current value. The complete key prevents an update from
reaching a different job. Repeating this acknowledgement succeeds while the
token remains current and preserves the first timestamp. Rotation rejects it.

```go
func acknowledge(ctx context.Context, jobs *postgres.PostgresRepository[Job],
    job Delivery,
) (bool, error) {
    return postgres.UpdateKey(ctx, jobs.As("j"),
        map[string]string{"UserID": job.UserID, "Kind": job.Kind},
        postgres.Where("j.Token", mink.FilterOpEq, job.Token),
        mink.SetIfNull("AcceptedAt", postgres.TransactionTime()))
}
```

`UpdateKey` requires a guard and returns `false, nil` for a missing row or
failed guard. The caller supplies the token comparison. For active-only
completion, combine it with `j.Until > TransactionTime()` using
`postgres.And` and include the observed version when relevant. For renewal
also require the existing deadline to precede the proposed deadline.
The existing `CompleteClaim`, `RenewClaim` and `ReleaseClaim` methods keep
requiring an active scalar-key lease.

## Patch due work without a lease

When delaying retries, move the selected deadline beyond the cutoff.
This example uses one application clock reading for both values. The queue
has a string `ID` tagged `pk` and a `time.Time` field `NextAt`.

```go
type Item struct{ ID string }

items, err := postgres.ClaimRows[Item](ctx, postgres.RowClaim{
    SelectQuery: postgres.SelectQuery{
        From: orders.As("o"), Fields: map[string]string{"ID": "o.ID"},
        Where: postgres.Where("o.NextAt", mink.FilterOpLte, now),
        OrderBy: []mink.OrderBy{{Field: "o.NextAt"}, {Field: "o.ID"}},
        Limit: 25,
    },
}, mink.Set("NextAt", now.Add(15*time.Minute)))
```

For nullable retries, set `Coalesce: map[string]string{"o.NextAt": "o.PaidAt"}`
on the claim to sort by `COALESCE(o.next_at, o.paid_at)`. Match the
`OrderBy` spelling exactly. Both columns must be compatible queue timestamps.
This affects sorting only. Use `Or` to select null timestamps or values
strictly below a cutoff, and `NotExists` to exclude completed work.

For a delivery, select only queued rows and patch the state to sending,
increment the attempt with `mink.Increment("Attempts", 1)` and record the
claim time. Return the updated attempt, derive a stable message identifier
from it and the job key, and insert the audit row in the same transaction.
Commit before sending. Reconcile interrupted or uncertain sends before
making them eligible again. The complete example and failure cases are in
`adapters/postgres/claim_patch_test.go`.

## Ordering, locking and errors

- Both APIs are specific to the PostgreSQL adapter. No existing repository
  interface changes. Other adapters do not advertise this capability.
- Every queue key component must be a nonempty string mapped to non-null
  text or UUID and explicitly tagged `pk`. Rows with empty keys are skipped.
  The database must enforce the declared primary keys. Treat them as
  immutable. The adapter checks model mappings without inspecting the
  database catalog during each claim.
- Require a positive limit. End the queue order with the full key in model
  declaration order. A literal string equality in the required conjunction
  fixes a key component and lets you omit it from the order. Include all
  key components and any generated token in the returned fields.
- One statement selects eligible rows using `FOR UPDATE OF … SKIP LOCKED`,
  updates up to the limit by the complete key and returns results in the
  original selection order. Queue values reflect the persisted patch.
  Related values come from the selection snapshot. Only the queue is
  locked. Join to a single explicitly tagged primary key, or use `Exists`
  for multiple witnesses. Left joins and `DISTINCT` are unavailable here.
- A nonempty patch is required without a lease. The application must make
  claimed work ineligible to avoid immediate repeat selection. Set, set
  if null, increment and maximum read the pre-update row.
- A standalone operation owns its transaction and rolls back on execution
  or decoding errors. Bind `From` or the update target with
  `repo.WithTx(tx).As("q")` for a caller-owned transaction. Roll back on
  **every** error, including a projection error after PostgreSQL executed
  the update. Commit before dispatching. After an uncertain commit,
  reconcile persisted state before initiating an external effect.
- Invalid mappings and options wrap `mink.ErrInvalidQuery`. Database and
  cancellation errors retain their causes. Read committed is suitable for
  competing workers. At higher isolation, retry the complete transaction
  after a serialization failure such as SQLSTATE `40001`.
