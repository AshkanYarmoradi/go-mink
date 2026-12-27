---
title: Relational read models
sidebar_position: 14
---

# Relational read models

Use `postgres.Select[Result]` to project fields from several read models in one
PostgreSQL statement. The query compares related rows on the database's
statement snapshot at `READ COMMITTED`. At stronger isolation levels the
caller's transaction determines which versions are visible. This API lives in
`go-mink.dev/adapters/postgres` and leaves the repository interfaces unchanged.
Other adapters do not offer this operation.

## Find workspaces with no live owner

The application decides which workspaces and users count as live. The query
below returns up to 500 user-owned workspaces ordered by their unique ID. It
selects only the three fields in `Orphan`. The repositories use the same
`*sql.DB` and map to the tables in the application's schema.

```go
type Workspace struct {
    ID        string  `mink:"workspace_id,pk"`
    Name      string
    OwnerID   *string `mink:"owner_id,nullable"`
    OwnerType string
    Status    string
}

type User struct {
    ID     string  `mink:"clerk_user_id,pk"`
    Status *string `mink:"status,nullable"`
}

type Orphan struct {
    ID      string
    Name    string
    OwnerID *string
}

func listOrphans(ctx context.Context, workspaces *postgres.PostgresRepository[Workspace],
    users *postgres.PostgresRepository[User],
) ([]Orphan, error) {
    return postgres.Select[Orphan](ctx, postgres.SelectQuery{
        From: workspaces.As("w"),
        Fields: map[string]string{
            "ID": "w.ID", "Name": "w.Name", "OwnerID": "w.OwnerID",
        },
        Where: postgres.And(
            postgres.Where("w.OwnerType", mink.FilterOpEq, "user"),
            postgres.Where("w.Status", mink.FilterOpNe, "deleted"),
            postgres.NotExists(users.As("u"), postgres.And(
                postgres.Where("u.ID", mink.FilterOpEq, postgres.Column("w.OwnerID")),
                postgres.Where("u.Status", mink.FilterOpNe, "deleted"),
            )),
        ),
        OrderBy: []mink.OrderBy{{Field: "w.ID"}},
        Limit:   500,
    })
}
```

`Exists` tests whether any related row matches. `NotExists` succeeds when
there are none. Multiple matches leave the outer row count unchanged. SQL
comparisons involving `NULL` yield unknown, so a missing user, a null owner ID
or a user with a null status all satisfy the `NotExists` above. Add an explicit
`postgres.Where("w.OwnerID", mink.FilterOpIsNotNull, nil)` to exclude null
owner IDs. Use `FilterOpIsNull` with `nil` to match missing values.

## Read fields from a related row

Each `Join` matches a field from an earlier relation to the joined repository's
configured single key. Tag that field `pk` and enforce uniqueness in the
database. Inner joins can use the fallback ID mapping. A [left join](./relational-counts.md)
requires an explicit key tag. This inner join drops rows with a null or missing match and returns at
most one row per workspace. Use an existence test for one-to-many relations.

```go
type OwnerStatus struct {
    WorkspaceID string
    UserStatus  *string
}

rows, err := postgres.Select[OwnerStatus](ctx, postgres.SelectQuery{
    From:    workspaces.WithTx(tx).As("w"),
    Joins:   []postgres.Join{{Table: users.As("u"), On: "w.OwnerID"}},
    Fields:  map[string]string{"WorkspaceID": "w.ID", "UserStatus": "u.Status"},
    Where:   postgres.Where("w.OwnerType", mink.FilterOpEq, "user"),
    OrderBy: []mink.OrderBy{{Field: "u.ID"}, {Field: "w.ID"}},
    Limit:   500,
})
```

`From` chooses the connection pool or transaction for the whole statement.
Joined and nested repositories supply metadata. If they use `WithTx`, they must
use the same transaction. The caller owns commit, rollback and retries.

## Page through distinct workspaces

Set `Distinct: true` to apply PostgreSQL `SELECT DISTINCT` to the complete
projection. For example, several ledger entries in the same expiry window can
belong to one workspace. Project just the workspace ID to get each workspace
once per result. The application supplies the conditions for eligible entries.

```go
type ExpiryEntry struct {
    ID          string `mink:"id,pk"`
    WorkspaceID string
    ExpiresAt   *time.Time `mink:"expires_at,nullable"`
}

type WorkspaceKey struct{ ID string }

func expiryPage(ctx context.Context, ledger *postgres.PostgresRepository[ExpiryEntry],
    from, through time.Time, after string, limit int,
) ([]WorkspaceKey, error) {
    return postgres.Select[WorkspaceKey](ctx, postgres.SelectQuery{
        From:     ledger.As("l"),
        Fields:   map[string]string{"ID": "l.WorkspaceID"},
        Distinct: true,
        Where: postgres.And(
            postgres.Where("l.ExpiresAt", mink.FilterOpGt, from),
            postgres.Where("l.ExpiresAt", mink.FilterOpLte, through),
            postgres.Where("l.WorkspaceID", mink.FilterOpGt, after),
        ),
        OrderBy: []mink.OrderBy{{Field: "l.WorkspaceID"}},
        Limit:   limit,
    })
}
```

PostgreSQL filters and removes duplicates before applying the order and limit.
Pass the last ID as `after` on the next page. Use a single repeatable-read
transaction if all pages must observe the same snapshot. Adding a field to
`Fields` changes the comparison to include that value. Two projected tuples
with matching values and `NULL` in the same positions count as one.

Every `OrderBy` field in a distinct query must be projected. Go names and
mapped names for the same column are interchangeable within an alias.
`ClaimJoined` requires individual queue rows and rejects `Distinct`. Both
validation failures wrap `mink.ErrInvalidQuery` before execution. The default
`Distinct: false` keeps repeated results.

## Decide and update in one statement

Use `UpdateJoined` to recheck a claim against related rows and record the
decision with PostgreSQL `UPDATE ... FROM ... RETURNING`. For example, a
worker can suppress a follow-up when the recipient already has an active
workspace. The application supplies the eligibility and suppression rules.

```go
guard := postgres.JoinedUpdate{
    Alias: "m",
    Joins: []postgres.Join{
        {Table: preferences.As("p"), On: "m.UserID"},
        {Table: contacts.As("u"), On: "p.UserID"},
    },
    Where: postgres.And(
        postgres.Where("m.State", mink.FilterOpEq, "pending"),
        postgres.Where("m.Token", mink.FilterOpEq, job.Token),
        postgres.Where("m.Until", mink.FilterOpGt, now),
        postgres.Where("u.Status", mink.FilterOpEq, "active"),
        postgres.Where("p.Consent", mink.FilterOpEq, true),
        postgres.Where("p.Version", mink.FilterOpEq, postgres.Column("m.ConsentVersion")),
    ),
}
suppress := postgres.And(
    postgres.Where("m.Kind", mink.FilterOpEq, "followup"),
    postgres.Exists(workspaces.As("w"), postgres.And(
        postgres.Where("w.OwnerType", mink.FilterOpEq, "user"),
        postgres.Where("w.OwnerID", mink.FilterOpEq, postgres.Column("m.UserID")),
        postgres.Where("w.Status", mink.FilterOpEq, "active"),
    )),
)
row, err := messages.UpdateJoined(ctx, job.ID, guard,
    postgres.Case("State", suppress, "suppressed", "sending"))
if err != nil {
    return err
}
if row == nil || row.State != "sending" {
    return nil
}
// The standalone write has committed. Use an idempotency key for delivery.
```

The target ID and a nonempty `Where` must match. A missing target, missing
join partner, rejected guard or suppressed update returns `nil, nil`. A
successful update returns the persisted target model, including unchanged
fields. Use inner joins to unique keys and correlated `Exists` tests for
one-to-many relationships. The dispatch fixture in
`adapters/postgres/dispatch_test.go` also checks membership and nested
existence conditions.

`Case` takes an unqualified target field, a condition and two bound literal
values. SQL false and unknown select the second value. Both values are
validated before execution. Use `nil` for a nullable pointer field. Combine
it with ordinary assignments on other fields. All assignments see the
pre-update row. Duplicate fields and key changes are invalid.

At read committed isolation, a competing update waits for the target row
and rechecks its guard. The joined rows come from the statement snapshot
and remain available to other writers. The standalone call commits after
scanning. With `messages.WithTx(tx).UpdateJoined`, commit before dispatch
and roll back on any error. Driver errors retain their causes. This operation
is specific to the PostgreSQL adapter.

### Recover interrupted delivery

Lease expiry alone leaves a row in `sending` outside a pending-only queue.
If the worker crashes, reconcile the external delivery first. Record a
confirmed success. If the outcome is unknown, retry only when the provider
deduplicates requests using the original delivery key. Otherwise leave the
row for reconciliation. When a retry is safe, fence it with the expired
token and version.

```go
requeued, err := messages.UpdateWhere(ctx, job.ID, mink.And(
    mink.Where("State", mink.FilterOpEq, "sending"),
    mink.Where("Token", mink.FilterOpEq, job.Token),
    mink.Where("ConsentVersion", mink.FilterOpEq, job.Version),
    mink.Where("Until", mink.FilterOpLte, now),
), mink.Set("State", "pending"), mink.Set("Token", nil), mink.Set("Until", nil))
```

If the guard fails, another worker may have changed the row. The next
successful claim must check eligibility again and use a fresh lease token.
Keep the delivery idempotency key stable across claims.

## Validation and results

- Qualify each field by alias and Go name or mapped column name. Aliases must
  be distinct in scope and valid identifiers of up to 63 ASCII characters.
  An existence test can reference outer aliases. Its own alias stays local.
- Use `postgres.Column` for a column comparison. Plain values and the limit
  become bound parameters. Supported tests are equality, inequality, ordered
  comparisons, string `LIKE`, the two null tests and
  `postgres.IsDistinctFrom`. Use the latter to compare two nullable fields
  when two NULLs should be equal and one NULL counts as a difference.
  For a nil literal use `FilterOpIsNull` or `FilterOpIsNotNull`. Both columns in a
  `LIKE` comparison must map to text or character types. A string mapped to
  `uuid` cannot be used for a pattern match. Use `And` and `Or` for
  nonempty groups. Omitting `Where` includes all matching rows.
- Joins and column comparisons require compatible Go types and PostgreSQL
  mappings. For example, `text` and `varchar(60)` can match. A UUID-backed
  string requires another UUID column. The adapter recognizes character,
  numeric, date and timestamp, boolean, UUID, bytea, JSONB and interval
  types. Compare exact numbers with exact numbers and floating-point values
  with floating-point values. Compare zoned timestamps only with other zoned
  timestamps. Dates can match local timestamps. These rules prevent rounding
  and daylight-saving transitions from turning a unique key into multiple
  matches. Unknown mappings and plain JSON are rejected for column comparisons
  before execution.
- Map each exported result field explicitly. Use matching scalar types,
  `time.Time` or `[]byte`. Pointer and value forms can be compared. A pointer
  in the result preserves `NULL` as `nil`. Scanning `NULL` into a non-pointer
  numeric, string, boolean or time field fails.
- Order is unspecified without `OrderBy`. End the order with a unique field
  to break ties before the limit applies. A zero limit is unbounded.
- Invalid metadata, unsupported comparisons and negative limits wrap
  `mink.ErrInvalidQuery` before execution. An empty result has length zero
  and no error. Execution and scan errors preserve their causes and discard
  partial results.
