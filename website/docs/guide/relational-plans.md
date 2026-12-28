# PostgreSQL relational plans

Use a repository for reads and patches of a mapped model. Use
[ordered claims](./ordered-claims.md) for a lease with a token. The
`go-mink.dev/adapters/postgres/rel` package covers operations that need a
single statement across physical relations, including a write driven by
the rows returned from another write. It has no memory implementation.

## Choose a transaction boundary

Pass a PostgreSQL `*sql.DB` (pgx or lib/pq) for a standalone operation or
an existing PostgreSQL `*sql.Tx` to share the caller's transaction. The
caller owns commit, rollback, isolation and retry. A pool operation does
not start a multi-statement transaction. Under read committed each
statement takes its own snapshot. Use a stronger isolation level or
explicit locks when an invariant spans multiple statements.

The following helper records a change only when the old state and
revision match. A constraint failure on the history table also rolls
back the state change.

```go
import (
    "context"
    "database/sql"

    "go-mink.dev/adapters/postgres/rel"
)

func archive(ctx context.Context, tx *sql.Tx, id string, revision int64) (bool, error) {
    items := rel.Table("catalog", "items", "i")
    history := rel.Table("catalog", "history", "h")
    guard := rel.And(
        items.Col("id").Eq(rel.Value(id)),
        items.Col("revision").Eq(rel.Value(revision)),
        items.Col("archived_at").IsNull(),
    )
    archived := rel.Changes("archived", rel.Update(items, guard,
        rel.Set("archived_at", rel.TransactionTime()),
    ).Returning("id", "archived_at"))

    result, err := rel.Insert(history, []string{"item_id", "at"}, rel.Query{
        From: archived, Columns: archived.Columns("id", "archived_at"),
    }).Exec(ctx, tx)
    if err != nil {
        return false, err
    }
    n, err := result.RowsAffected()
    return n == 1, err
}
```

* `Changes` exposes only the rows actually returned by the first
  mutation. The dependent insert processes each returned row. A rejected
  guard yields zero input rows. The example assumes a unique item ID and
  no trigger suppressing the history insert.
* `WithEffects` runs independent mutations as data-changing common table
  expressions in the same statement. Use disjoint rows. Execution order
  is unspecified and sibling statements cannot read each other's writes.
  Only the main command contributes to `RowsAffected`. A main command
  affecting zero rows still runs the independent effects.
* `OnConflict` accepts an explicit unique key and an optional guard.
  `Excluded` refers to the proposed row. All assignments see the same old
  target values. Unspecified insert columns retain database defaults.
* `Exec` expects no returning columns. `Returning(...).Scan` scans the
  first returned row, with `sql.ErrNoRows` for no match. A multi-row
  write still changes **all** matches. A scan conversion failure after
  execution cannot undo an autocommitted write.

## Select and lock a bounded set

```go
jobs := rel.Table("catalog", "jobs", "j")
holds := rel.Table("catalog", "holds", "h")
blocked := rel.Exists(rel.Query{
    From: holds,
    Where: holds.Col("job_id").Eq(jobs.Col("id")),
})
q := rel.Query{
    From: jobs, Columns: jobs.Columns("id", "revision"),
    Where: rel.And(jobs.Col("due_at").Le(rel.TransactionTime()), rel.Not(blocked)),
    Order: []rel.Order{rel.Asc(jobs.Col("due_at")), rel.Asc(jobs.Col("id"))},
    Limit: 1, ForUpdate: true, SkipLocked: true,
}
var id string
var revision int64
err := q.Scan(ctx, tx, &id, &revision)
```

A locking read needs a transaction. Only the base table is locked.
Competing workers skip locked rows, so a temporarily empty result
does not prove the queue is empty. Finish the follow-up write and
commit before running external effects. A locking selection inside a
mutation can use the pool because the lock lasts through that statement.

`Query.Rows` streams the projection in column order. Close the stream
and check `Err`. A limit of zero is unbounded. Include a unique
tie-breaker for deterministic limits and window ranks. `Exists` preserves
outer cardinality. Joins can multiply rows. `Left` and `LeftLateral`
produce nulls when the right side is missing. A filter matches only
SQL true. `JSONText` returns SQL null for missing keys and JSON null.
`OrderedText` binds an array and exposes `value` and one-based
`ordinal` columns. Duplicates are retained until explicitly grouped.

## Validation and support

The API takes exact, quoted physical names. An empty schema uses the
connection's search path. Choose tables, fields and allowed scopes in
trusted code. Use [table definitions](./transactional-writes.md) for
bootstrap DDL and [catalog inspection](./schema-inspection.md) for
physical schema checks. Quoting identifiers alone cannot authorize a query.
Reuse each `Source` for its column references. The compiler checks
identifier lengths, alias scope, derived columns, projection width,
guards, assignments and lock shapes before execution. The database
resolves physical fields, constraints, operand types, nulls and
overflow. Bind data through `Value`. Keep plan inputs unchanged during
execution.

For a parameterized group key, build the expression once and reuse it in
`Columns`, `GroupBy` and `Order`. PostgreSQL compares parameter positions
when checking a grouped projection. Constructing another expression with
the same input value creates a separate parameter.

```go
kind := items.Col("data").JSONText("kind")
byKind := rel.Query{
    From: items, Columns: []rel.Expr{kind, rel.Count()},
    GroupBy: []rel.Expr{kind}, Order: []rel.Order{rel.Asc(kind)},
}
```

Invalid plans match `mink.ErrInvalidQuery`. Unsupported handles match
`postgres.ErrStatementHandle`. Check driver errors with `errors.As`
and cancellation with `errors.Is`. Use the adapter package directly
when PostgreSQL is a deployment requirement. No backend-independent
interface or automatic fallback is provided. PostgreSQL 17 is tested.
`DateBin` requires a server with `date_bin` (PostgreSQL 14 or newer).
There is no version probe before each operation.

For a simple server timestamp use `UpdateMany` with `mink.Set` or
`mink.SetIfNull` and `postgres.TransactionTime()` or `postgres.WallTime()`
on a mapped timestamptz field. A predicate can match an empty string key.
The stricter nonempty queue key contract of `UpdateKey` is unchanged.
