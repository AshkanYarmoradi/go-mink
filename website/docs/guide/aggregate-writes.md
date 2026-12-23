---
title: Aggregate writes
sidebar_position: 15
---

# Aggregate writes

Use PostgreSQL's `UpsertSum` to replace a stored projection with a filtered
integer total. One `INSERT ... SELECT ... ON CONFLICT ... RETURNING` statement
reads the source, writes one destination row and returns that row. This
operation is available on PostgreSQL repositories and their `WithTx` wrappers.
Other adapters do not implement it.

## Recompute a workspace balance

The application chooses the workspace, the minimum allowed balance and the
timestamp. Pass the same workspace ID to both the source filter and the
destination key. Use an index on the ledger's workspace column and a unique
key on the account's workspace column.

```go
type Entry struct {
    EntryID     string `mink:"entry_id,pk"`
    WorkspaceID string `mink:"workspace_id,index"`
    Delta       int
}

type Account struct {
    WorkspaceID string `mink:"workspace_id,pk"`
    Balance     int
    UpdatedAt   time.Time
}

func recompute(ctx context.Context, accounts *postgres.PostgresRepository[Account],
    ledger *postgres.PostgresRepository[Entry], id string, at time.Time,
) (*Account, error) {
    return accounts.UpsertSum(ctx, postgres.SumUpsert{
        Source:   ledger.As("l"),
        Where:    postgres.Where("l.WorkspaceID", mink.FilterOpEq, id),
        Sum:      "l.Delta",
        Target:   "Balance",
        Minimum:  new(int64(0)),
        Conflict: []string{"WorkspaceID"},
        Insert: []mink.Assignment{
            mink.Set("WorkspaceID", id),
            mink.Set("UpdatedAt", at),
        },
    })
}
```

The example writes zero for an empty ledger or a negative total. A new
account receives database defaults for omitted columns. An existing account
gets the recomputed balance and timestamp, preserving its other fields.
A trigger that suppresses the write returns `nil, nil`.

## Values and failure modes

- Supply a qualified source field and an explicit
  [condition](./relational-queries.md). `Insert` must supply one non-null literal
  per conflict key. Omit the computed field from `Insert`. On conflict the
  computed field and supplied non-key fields take the proposed insert values.
- Use signed `int16`, `int32`, `int` or `int64` fields mapped to PostgreSQL
  integer columns. The default `int` mapping uses the 32-bit `integer` range.
  The sum uses PostgreSQL's exact integer or numeric arithmetic. It skips
  `NULL` inputs and treats an empty or all-null set as zero. Leave `Minimum`
  nil to keep signed totals, or provide a floor within the destination range.
- Invalid metadata and unsupported operations wrap `mink.ErrInvalidQuery`
  before mutation. Overflow and constraint violations reject the statement.
  Errors preserve the underlying cause for `errors.Is` and `errors.As`.

## Transactions and concurrent writers

Both repositories must use the same `*sql.DB`. A standalone call commits
after scanning the result. Use `accounts.WithTx(tx).UpsertSum(ctx, request)`
to include pending ledger writes in the caller's transaction. Any transaction
on the source must be the same `tx`. The caller owns commit, rollback on
error and retries.

At `READ COMMITTED`, the total reflects ledger entries visible when the
statement began. Waiting for an account lock does not refresh that total.
A concurrent ledger commit can therefore require a later recomputation.
Coordinate writers per workspace if the stored total must track every
concurrent change. Stronger isolation levels use the transaction's snapshot
and can surface serialization failures.
