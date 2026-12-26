---
title: Optional joins, counts and seek pagination
---

# Optional joins, counts and seek pagination

Use these PostgreSQL reads with the repositories and alias rules from
[relational read models](./relational-queries.md). Each call issues one
statement. The APIs are functions in `go-mink.dev/adapters/postgres` and
require a PostgreSQL `Relation`. The memory adapter and the portable repository
interfaces do not expose them.

## Count rows even when related data is absent

Suppose an item can be paid either on its own row or on a separate access
projection. The following query keeps paid items even when that projection
has no row.

```go
type Item struct {
    ID        string `mink:"item_id,pk"`
    Workspace string `mink:"workspace_id"`
    Stage     string
    Paid      bool
    DeletedAt *time.Time `mink:"deleted_at,nullable"`
}

type Access struct {
    ItemID  string `mink:"item_id,pk"`
    Enabled bool
    Paid    *bool `mink:"paid,nullable"`
}

func paidItems(ctx context.Context, items *postgres.PostgresRepository[Item],
    access *postgres.PostgresRepository[Access],
) (int64, error) {
    q := postgres.SelectQuery{
        From: items.As("i"),
        Joins: []postgres.Join{
            postgres.LeftJoin(access.As("a"), "i.ID",
                postgres.Where("a.Enabled", mink.FilterOpEq, true)),
        },
        Where: postgres.And(
            postgres.Where("i.Stage", mink.FilterOpEq, "preview"),
            postgres.Where("i.DeletedAt", mink.FilterOpIsNull, nil),
            postgres.Or(
                postgres.Where("i.Paid", mink.FilterOpEq, true),
                postgres.Where("a.Paid", mink.FilterOpEq, true),
            ),
        ),
    }
    return postgres.Count(ctx, q, "")
}
```

`LeftJoin` matches a qualified field to the joined table's single, explicitly
tagged `pk` field. The database must enforce uniqueness, including on tables
managed with `WithAutoMigrate(false)`. A matching pair produces one row,
even when both flags are true. Use `postgres.Condition{}` for an unfiltered
key match.

The third argument is an additional `ON` predicate. Here a disabled or absent
access row supplies SQL `NULL` for all access fields. Moving the enabled check
to `Where` would discard those items. In a `Select` result, use pointers for
fields on the optional side. Project the optional key to distinguish a
missing row from a matched row whose paid flag is null. A left join cannot
be used in claims or updates.

## Group filtered rows

Given the query above, use the same filter to count by workspace.

```go
groups, err := postgres.CountBy[string](ctx, q, "i.Workspace", "")
if err != nil {
    return err
}
for _, group := range groups {
    fmt.Println(group.Key, group.Count)
}
```

- The empty final argument means `COUNT(*)`. Use `"a.ItemID"` for matched
  rows or `"a.Paid"` for non-null flags, including false. A group can have
  zero non-null flags.
- `Count` returns an `int64` and yields zero on empty input. `CountBy[K]`
  buffers one `GroupCount[K]` per group in ascending database order, with
  the null group last. Empty input yields no groups. Use a matching scalar
  or pointer key. Nullable and left-joined group keys require pointers so
  an empty string and a null remain separate.
- Counts accept only `From`, `Joins` and `Where`. The filter runs before
  grouping. A projection, ordering, limit or `Distinct` is invalid.

## Seek through timestamp ties

For a feed sorted newest first, store the exact timestamp and text primary
key of the last candidate. Both sort fields must belong to `From`. Use a
positive limit and descending order on both. The timestamp maps to
`timestamptz` and the unique text key requires an explicit `pk` tag.

```go
type Candidate struct {
    ID     string
    PaidAt time.Time
}

type Order struct {
    ID        string     `mink:"id,pk"`
    PaidAt    *time.Time `mink:"paid_at,nullable"`
    RevokedAt *time.Time `mink:"revoked_at,nullable"`
}

type Account struct {
    OrderID    string `mink:"order_id,pk"`
    AccountKey []byte
}

func candidates(ctx context.Context, orders *postgres.PostgresRepository[Order],
    accounts *postgres.PostgresRepository[Account], accountKey []byte, before Candidate,
) ([]Candidate, *Candidate, error) {
    q := postgres.SelectQuery{
        From: orders.As("o"),
        Joins: []postgres.Join{{Table: accounts.As("a"), On: "o.ID"}},
        Fields: map[string]string{"ID": "o.ID", "PaidAt": "o.PaidAt"},
        Where: postgres.And(
            postgres.Where("a.AccountKey", mink.FilterOpEq, accountKey),
            postgres.Where("o.PaidAt", mink.FilterOpIsNotNull, nil),
            postgres.Where("o.RevokedAt", mink.FilterOpIsNull, nil),
        ),
        OrderBy: []mink.OrderBy{
            {Field: "o.PaidAt", Desc: true},
            {Field: "o.ID", Desc: true},
        },
        Limit: 26,
    }
    rows, err := postgres.SelectBefore[Candidate](ctx, q, before.PaidAt, before.ID)
    if err != nil {
        return nil, nil, err
    }
    if len(rows) <= 25 {
        return rows, nil, nil
    }
    next := rows[24]
    return rows[:25], &next, nil
}
```

Use `postgres.Select[Candidate](ctx, q)` for a first page without a cursor.
`SelectBefore` adds an exclusive tuple comparison such as
`(paid_at, id) < ($1, $2)`. SQL excludes null timestamps and applies the
database's text collation. A matching B-tree index on
`(paid_at DESC, id DESC)` can serve the comparison and order. The API does
not create this index. Check the plan against your own data.

Reauthorize each candidate before exposing data. If a link disappeared or
access changed, keep the page cursor based on the last candidate examined.
The extra row belongs to the next page. Tests in
`adapters/postgres/select_page_test.go` compare consecutive pages with the
tuple predicate and inspect a representative index scan.

## Transaction and error behavior

Use `items.WithTx(tx).As("i")` as `From` to read in a caller-owned transaction.
The caller manages commit, rollback and retries. At read committed isolation,
separate calls can see different snapshots. Use a single repeatable-read
transaction when all counts or pages must agree.

Invalid mappings and unsupported combinations wrap `mink.ErrInvalidQuery`
before execution. A query, scan or iteration error preserves the underlying
cause and discards the buffered result. End the caller's transaction on
failure. These reads acquire no explicit row locks and perform no writes.
