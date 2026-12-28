---
title: Transactional reads and event evidence
---

# Transactional reads and event evidence

These APIs live in `go-mink.dev/adapters/postgres`. They preserve the caller's
transaction settings and never start a second transaction. At `READ COMMITTED`,
each statement sees one snapshot. A waiting row lock can follow a concurrent
update and recheck its predicate. At stronger isolation levels callers may
need to retry the whole transaction.

| Operation | PostgreSQL | Memory and other adapters |
| --- | --- | --- |
| `SelectForUpdate` | Caller-owned transaction | Unsupported |
| `StreamSelect`, `StreamSelectPage`, `AnyExists` | Pool or caller-owned transaction | Unsupported |
| `EvidenceQuery`, `StreamEvidence`, `EventReference`, `RedactEventData` | Pool, pinned connection or caller-owned transaction | Unsupported |

## Lock an order before changing it

Use the [relational query](./relational-queries.md) field mappings, joins,
filters and ordering. The following function reserves the first available
order. The order and customer repositories share a pool. Only the chosen
order is locked. The update runs in the same transaction.

```go
func reserve(ctx context.Context, db *sql.DB,
    orders *postgres.PostgresRepository[Order],
    customers *postgres.PostgresRepository[Customer]) error {
    tx, err := db.BeginTx(ctx, nil)
    if err != nil {
        return err
    }
    defer tx.Rollback()

    pending := orders.WithTx(tx)
    rows, err := postgres.SelectForUpdate[struct{ ID string }](ctx, postgres.SelectQuery{
        From: pending.As("o"),
        Joins: []postgres.Join{{Table: customers.As("c"), On: "o.CustomerID"}},
        Fields: map[string]string{"ID": "o.ID"},
        Where: postgres.And(
            postgres.Where("o.State", mink.FilterOpEq, "ready"),
            postgres.Where("c.Active", mink.FilterOpEq, true),
        ),
        OrderBy: []mink.OrderBy{{Field: "o.CreatedAt"}, {Field: "o.ID"}},
        Limit: 1,
    }, postgres.RowLock{Of: []string{"o"}, SkipLocked: true})
    if err != nil {
        return err
    }
    if len(rows) == 0 {
        return sql.ErrNoRows
    }
    applied, err := pending.UpdateWhere(ctx, rows[0].ID,
        mink.Where("State", mink.FilterOpEq, "ready"), mink.Set("State", "reserved"))
    if err != nil {
        return err
    }
    if !applied {
        return sql.ErrNoRows
    }
    return tx.Commit()
}
```

`SelectForUpdate` returns a nil slice and nil error when nothing qualifies.
It acquires locks without updating columns or firing update triggers. Specify
at least one base or inner-join alias in `Of`. Repeated or unknown aliases,
nullable join targets, `DISTINCT` and an unbound `From` fail with
`mink.ErrInvalidQuery`. The default waits for conflicting row locks.
`SkipLocked` skips busy candidates, so the first available item may differ
from the first item in the requested order. Locks remain until the caller
commits or rolls back. After cancellation or a database error, roll back and
inspect the wrapped cause before deciding whether to retry.

## Check independent tables

`AnyExists` combines positive `Exists` predicates with OR in one scalar
statement. No parent row is required. Each predicate opens its own alias
scope. The first relation chooses the executor. Other relations must use
the same pool and any explicitly bound transaction must match.

```go
found, err := postgres.AnyExists(ctx,
    postgres.Exists(items.WithTx(tx).As("i"),
        postgres.Where("i.OwnerID", mink.FilterOpEq, ownerID)),
    postgres.Exists(invoices.As("v"), postgres.And(
        postgres.Where("v.PayerID", mink.FilterOpEq, ownerID),
        postgres.Where("v.Kind", mink.FilterOpEq, "pack"),
    )),
)
```

Only `false, nil` means no witness matched. Handle the error before using
the result. A comparison involving a SQL NULL produces no match here.

## Stream typed rows

`StreamSelect` runs the same statement as `Select`. It keeps no result
slice. The driver may buffer network data. The example stores only the
grouped copy and preserves a usable prefix on terminal failure.

```go
type Payment struct {
    ID string
    AccountID string
    PaidAt *time.Time
}

func payments(ctx context.Context, invoices *postgres.PostgresRepository[Invoice]) (map[string][]Payment, error) {
    rows, err := postgres.StreamSelect[Payment](ctx, postgres.SelectQuery{
        From: invoices.As("i"),
        Fields: map[string]string{"ID": "i.ID", "AccountID": "i.AccountID", "PaidAt": "i.PaidAt"},
        OrderBy: []mink.OrderBy{{Field: "i.AccountID"}, {Field: "i.CreatedAt"}, {Field: "i.ID"}},
    })
    if err != nil {
        return nil, err
    }
    defer rows.Close()
    grouped := make(map[string][]Payment)
    for rows.Next() {
        payment, err := rows.Scan()
        if err != nil {
            return nil, err
        }
        grouped[payment.AccountID] = append(grouped[payment.AccountID], payment)
    }
    return grouped, rows.Err()
}
```

A conversion error belongs to the current `Scan`. Applications that can
skip a malformed row may advance with `Next` again. Check `Err` after
iteration for cancellation and terminal failures. Exhaustion releases
the result. On early exit call `Close`, including before reusing a caller
transaction. Repeated closes are safe. The eager `Select` continues to
discard partial results on either kind of error.

Use `postgres.StreamSelectPage[Payment](ctx, query, offset)` to page a
stream. It requires an explicit `OrderBy`, a nonnegative offset and a
nonnegative `query.Limit`. A page size of zero returns no rows. The
database applies both bounds before scanning, so skipping a malformed
row can leave a short page. Choose a unique tie-breaker. Use one
repeatable-read transaction for a stable view across multiple calls.

## Read event evidence

`EvidenceQuery` reads raw stored events visible to one statement. A higher
committed position can appear while a lower position is still pending.
Use `LoadFromPosition` for resumable consumption and checkpoints. Evidence
reads include the caller's own uncommitted changes when bound to a transaction.

```go
value := "team-42"
query := postgres.EvidenceQuery{
    Schema: "audit", EventTypes: []string{"Posted", "Corrected"},
    Field: "team", Equal: &value, Since: &start, Limit: 100,
}
events, err := query.Payloads(ctx, tx)
```

Pass a PostgreSQL `*sql.DB`, `*sql.Conn` or `*sql.Tx`. Schema takes one
SQL identifier spelling. Unquoted names fold to lowercase. `Payloads`
returns stream IDs and raw JSON ordered by global position. `Streams`
returns sorted distinct stream IDs. `Latest` requires a field filter and
returns the maximum UTC timestamp per field text and stream, ordered by
those two keys. Each method executes a separate statement. `Since` includes
the boundary and `Limit` applies after sorting and grouping. Zero means
unbounded. A scan failure discards results. A terminal iteration error
accompanies the usable prefix.

Use `Equal` for exact text or `Prefixes` for any literal prefix, including
characters such as `%` and `_`. Supply event types unless searching by
prefix across all types. A field names a single top-level key. PostgreSQL
`->>` converts values to text, so JSON number `123` and string `"123"`
both match the text `123`. Missing keys and JSON null never match. Choose
fields with a consistent stored type. The adapter binds keys and values
as parameters. It performs no decryption, upcasting or access checks.

## Inspect stream prefixes

`StreamEvidence` uses the exact catalog schema name, including case.
Pass literal stream prefixes once each. An empty prefix matches every
stream. The same handle, visibility and error rules as `EvidenceQuery`
apply. Each call issues one statement.

```go
scope := postgres.StreamEvidence{
    Schema: "audit",
    Prefixes: []string{"order-", "order-bulk-"},
}
page, err := scope.PayloadsAfter(ctx, tx, cursor, []string{"Posted"}, 100)
```

`PayloadsAfter` reads raw data strictly after the cursor in global order.
Each matching event appears once. Zero limit returns no rows. Use
`StreamsSince` for distinct IDs touched at or after a timestamp, without
an ordering guarantee. `TypeCounts` groups and sorts by prefix and event
type. `MissingCustomAfter` counts missing, JSON null and empty-string
custom metadata values after an exclusive cursor. The grouped methods
count a stream like `order-bulk-42` under both matching prefixes.

## Find references for an audit

```go
ref := postgres.EventReference{
    Schema: "audit", Value: "team_7%", TenantID: true,
    CustomKeys: []string{"team"}, QuotedData: true,
}
matches, err := ref.AuditAfter(ctx, db, cursor, 100)
```

Use SQL identifier spelling for `Schema`. The enabled sources are
alternatives. Tenant and custom metadata use text equality. Quoted data
searches JSONB text for the literal JSON string PostgreSQL produces
from `Value`. Percent signs and underscores have no wildcard meaning.
It can also match object keys. Apply authorization separately. Add
`StreamID` or `EventType` for exact filters. The result contains raw
payloads and metadata after the exclusive cursor in ascending position
order. Zero limit returns no rows. Any error discards the result.

This audit includes only row versions whose transaction predates the
snapshot's oldest active transaction. A committed rewrite can therefore
temporarily hide an old position while later positions remain visible.
Neither this audit nor a statement-visible evidence read provides a
resumable checkpoint. Use the event feed for that guarantee.

For long retention, run the audit on a pool or in a fresh read-only
transaction. PostgreSQL can preserve a frozen row's original 32-bit
transaction ID. A reader without an assigned transaction ID treats
negative signed ages as historical. A writer must exclude those ages
because its own child transactions can produce them. After a full ID
cycle, a reused ID can match the active window. Use an independent
durable audit log when complete history across ID reuse is required.

## Redact stored data

`postgres.RedactEventData(ctx, tx, schema, streamID, version, data)`
replaces one stored JSONB payload in place, without appending an event.
It preserves event identity, position, type, timestamp and metadata.
Use SQL identifier spelling for the schema. PostgreSQL validates the
JSON. A missing event returns zero affected rows and no error.

Use `postgres.RedactEventDataIfMatch(ctx, tx, schema, streamID, version, expected, data)`
when a replacement depends on data you read earlier. Pass the original raw
payload as `expected` and the edited copy as `data`. PostgreSQL checks JSONB
equality under the event's row lock in the same statement as the update.
Whitespace and object key order do not matter. A missing event, changed
payload or nil expectation returns zero and `postgres.ErrConcurrencyConflict`.
Pass `[]byte("null")` for JSON null. On conflict, reload the current payload
and reapply the intended removals so a retry preserves other redactions.
Use `RedactEventData` only for deliberate replacement regardless of prior data.

For field-encrypted events, start from the raw stored JSON object and
change only unencrypted fields. Keep each encrypted value at its original
path. A sealed parent already covers all its descendants. PostgreSQL
locks the event before checking the encryption marker and payload.
Replacing an encrypted object with a scalar or changing a sealed value
returns `postgres.ErrEncryptedEventData` and leaves the row intact.
This operation needs read access to the payload and metadata along with
permission to update the payload. It never requests encryption keys.

Restrict this operation to authorized maintenance code. Pass the same
caller-owned transaction for a batch and roll back the entire transaction
on any error. Passing a pool or pinned connection creates one transaction
per call. Inspect wrapped database or cancellation errors with `errors.As`
or `errors.Is`. No automatic retry occurs.
