---
title: Schema inspection
---

# Schema inspection

Use `adapters.SchemaInspector` to check several tables in one database
snapshot. The PostgreSQL adapter implements this optional capability on
its pool and on the `MigrationQuerier` passed to a [migration
verifier](./verified-migrations.md). The memory adapter has no physical
catalog. Check for the capability before starting a deployment that requires
it. Existing verifiers can continue to use `QueryRowContext`.

## Inspect a pool or transaction

```go
package deploy

import (
    "context"
    "fmt"

    "go-mink.dev/adapters"
    "go-mink.dev/adapters/postgres"
)

func check(ctx context.Context, inspector adapters.SchemaInspector) error {
    tables, err := inspector.InspectSchema(ctx, "catalog", "items", "orders")
    if err != nil {
        return err
    }
    if _, ok := tables["items"]; !ok {
        return fmt.Errorf("missing catalog.items")
    }
    orders := tables["orders"]
    if !orders.Columns["received_at"].Nullable ||
        !orders.Checks["positive_quantity"].Validated ||
        !orders.Indexes["orders_by_item"].Valid {
        return fmt.Errorf("incomplete catalog.orders migration")
    }
    return nil
}

func verify(ctx context.Context, tx adapters.MigrationQuerier, file string) error {
    inspector, ok := tx.(adapters.SchemaInspector)
    if !ok {
        return fmt.Errorf("cannot inspect schema for %s", file)
    }
    return check(ctx, inspector)
}

func verifyPool(ctx context.Context, db *postgres.PostgresAdapter) error {
    return check(ctx, db)
}
```

Assign `verify` to `MigrationBatch.Verify` for a batch where every pending
file must leave this shape. For a sequence with different postconditions,
choose checks by file name. The callback sees uncommitted DDL on the same
transaction. Returning an error rolls back all pending files and journal
entries. The adapter owns that transaction. Use its inspector only inside
the callback. A separate pool sees the committed schema.

For a PostgreSQL `*sql.DB`, `*sql.Conn`, `*sql.Tx` or `adapters.MigrationQuerier`,
call `postgres.InspectSchema(ctx, db, "catalog", "items", "orders")` directly.
The helper neither starts nor finishes a transaction. The caller retains
commit, rollback and retry responsibility. Treat a query or decoding error
as a failed verification. Wrapped driver errors remain available through
`errors.As`.

## Inspect role-visible columns and other PostgreSQL relations

`postgres.InspectCatalog` resolves physical names in one statement on the
supplied pool, connection, transaction or verifier handle. It includes views,
sequences and indexes. Missing relations are omitted. Use `Kind` to check the
PostgreSQL `pg_class.relkind` code when the kind matters.

```go
catalog, err := postgres.InspectCatalog(ctx, tx, "catalog", "items", "by_label")
if err != nil {
    return err
}
items := catalog["items"]
label, visible := items.VisibleColumns["label"]
idx := catalog["by_label"]
if !visible || !label.Nullable || !items.Constraints["label_format"] ||
    idx.Kind != "i" || !slices.Equal(idx.KeyNames, []string{"lower", "id"}) {
    return fmt.Errorf("incomplete item catalog")
}
```

`VisibleColumns` follows `information_schema.columns`, including the current
role's privileges. `Constraints` maps each name to its validation state.
`KeyNames` reports the index's own ordered attribute names, including
expression labels and excluding `INCLUDE` columns. An expression label alone
cannot establish the expression's meaning. Use `InspectSchema` for base
column names, uniqueness, partial-index flags and validity.

For a single existence check, `postgres.RelationExists(ctx, tx, name)`
binds a PostgreSQL relation spelling to `to_regclass`. Unqualified names
follow the connection's `search_path`. Any relation kind counts. A missing
relation returns `false, nil`. Malformed names can return a server error.

## Interpret the InspectSchema result

- Supply the exact schema and at least one table name separately. Names are
  bound as data and do not resolve through `search_path` or `WithSchema`.
  Pass `Order Lines` to inspect a table created as `"Order Lines"`. Use
  UTF-8 names of 1 through 63 bytes without NUL. Invalid input wraps
  `mink.ErrInvalidQuery`.
- Each existing ordinary or partitioned table has one map entry. Repeated
  requests for a table yield one entry. A missing schema or table yields no
  entry. Views are excluded. Use `column, ok := table.Columns["id"]` and
  require `ok && !column.Nullable` to verify a required column. A missing
  column also has a zero-value `Nullable` flag.
- `Columns` reports declared nullability, including `NOT NULL` inherited
  through nested domains. A constraint on array elements does not make
  the array column itself required.
  `Checks` contains named table checks and their validation state. A
  `NOT VALID` check exists with `Validated == false`.
- `Indexes` belongs to the table being inspected. It includes primary keys
  and indexes backing unique constraints. `KeyColumns` is in index order,
  excludes `INCLUDE` columns and has an empty name for each expression.
  `Valid` requires a valid, ready and live index.

## Verify the exact key

A migration may add new columns before removing an old unique constraint.
Verify the actual keys before relying on the new write behavior.

```go
func ready(table adapters.TableInfo) bool {
    var pair bool
    for _, idx := range table.Indexes {
        if idx.Unique && !idx.Primary && !idx.Partial &&
            len(idx.KeyColumns) == 1 && idx.KeyColumns[0] == "legacy_id" {
            return false
        }
        if idx.UniqueOn("source", "external_id") {
            pair = true
        }
    }
    return pair && table.Columns["legacy_id"].Nullable
}
```

The legacy check treats even an unfinished full unique index as a blocker.
`UniqueOn` requires one valid unique index on the exact set of named keys.
It rejects expression keys and duplicate names. Two separate single-column
indexes cannot satisfy a compound key. This example accepts either key order
and allows a partial pair index. Require `!idx.Partial` for a full key, or
check `idx.KeyColumns` directly for a specific order. A partial flag reports
only the presence of a predicate. Use a separate catalog check if the exact
predicate, null equality or collation matters.

Inspection reads metadata only. Keep explicit DDL and immutable migration
files for relaxing `NOT NULL` or replacing unique indexes. Additive read model
auto-migration and schema inspection do not apply those changes. Inspection
does not acquire application locks or guarantee that another session cannot
change the schema after the check.
