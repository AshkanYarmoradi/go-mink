---
title: PostgreSQL statements
---

# PostgreSQL statements

Use the repository and [typed queries](./transactional-reads.md) for ordinary reads and [typed writes](./transactional-writes.md) for mutations. When correctness depends on a PostgreSQL feature such as a lateral join, a data-modifying CTE or a physical table copy, keep that definition in the calling package. The adapter binds parameters, checks how the operation can run and manages the result.

## One transaction

This example adds a record through the repository and writes its audit row in the same transaction. The caller chooses isolation, checks the exact count and publishes external effects only after confirmed commit.

```go
func save(ctx context.Context, db *sql.DB, repo *postgres.PostgresRepository[Record],
    schema string, record *Record) error {
    tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
    if err != nil {
        return err
    }
    defer tx.Rollback()
    if err := repo.WithTx(tx).Insert(ctx, record); err != nil {
        return err
    }
    audit := postgres.Native("records.audit", postgres.Command, postgres.InTx,
        "INSERT INTO {{}} (record_id, recorded_at) VALUES ($1, now())",
        postgres.Ident(schema, "record_audit"))
    result, err := audit.Exec(ctx, tx, record.ID)
    if err != nil {
        return err
    }
    count, err := result.RowsAffected()
    if err != nil {
        return err
    }
    if count != 1 {
        return fmt.Errorf("expected one audit row, got %d", count)
    }
    return postgres.Commit(tx)
}
```

A caller transaction keeps its connection, local settings, permissions and isolation. Under read committed each statement sees its own snapshot. Use a single statement for a single snapshot, or choose repeatable read when a workflow needs the same snapshot across statements. No operation retries a failed transaction. A successful scan or affected count inside a transaction still requires commit.

| Binding | Accepted handle | Ownership |
| --- | --- | --- |
| `OnPool` | PostgreSQL `*sql.DB` | One standalone operation. Consecutive calls may use different sessions. |
| `InTx` | PostgreSQL `*sql.Tx` | Caller commits or rolls back. The migration verifier's scoped handle also accepts `One`. |
| `OnSession` | PostgreSQL `*sql.Conn` | Caller pins and closes. Use the transaction handle for an active transaction. |

Combine flags only if both modes preserve the contract. The adapter checks pools and pinned connections for pgx stdlib or lib/pq. A bare `*sql.Tx` has no public driver accessor. As with `WithTx`, obtain it from the PostgreSQL pool at the integration boundary. No probe runs on the transaction. An unsupported handle returns `ErrStatementHandle`. Invalid definitions and incompatible bindings return `mink.ErrInvalidQuery` before execution.

## Building a definition

Operation IDs and templates accept untyped string constants. Use a stable ID of up to 96 lowercase letters, digits, dots, underscores or hyphens, beginning with a letter. Keep runtime data in the argument list. PostgreSQL placeholders work with driver-compatible values such as UUIDs, byte slices, nullable values, timestamps, array wrappers and exact decimal strings with an explicit numeric cast.

```go
filters := []postgres.SQLPart{postgres.Fragment("created_at >= $1")}
args := []any{start}
if owner != nil {
    args = append(args, *owner)
    filters = append(filters, postgres.Fragment("owner_id = {{}}",
        postgres.Placeholder(len(args))))
}
page := postgres.Native("records.page", postgres.Many, postgres.OnPool|postgres.InTx,
    "SELECT id, created_at FROM {{}} WHERE {{}} ORDER BY created_at, id LIMIT 250",
    postgres.Ident(schema, "records"), postgres.JoinSQL(" AND ", filters...))
rows, err := page.Query(ctx, tx, args...)
if err != nil {
    return err
}
defer rows.Close()
for rows.Next() {
    var id string
    var created time.Time
    if err := rows.Scan(&id, &created); err != nil {
        return err
    }
    consume(id, created)
}
return rows.Err()
```

Place each `{{}}` at a token boundary outside strings, comments and quoted names. `Ident(schema, table)` quotes exact components separately. `Ident(table)` retains search path resolution. `SpelledIdent` accepts a single SQL identifier spelling for legacy configurations, folding unquoted ASCII case and preserving doubled quotes. Choose permitted tables and columns in application code. Quoting does not grant authorization. Keep the output of `SQLPart.SQL` in definition tests.

## Results and failures

- `One` uses `QueryRow(...).Scan(...)`. An empty result, including a rejected guard with `RETURNING`, yields `sql.ErrNoRows`. As with database/sql, only the first row is scanned. Enforce uniqueness or a deterministic limit in the query.
- `Many` uses `Query`. An empty result has no rows and no error. A scan failure applies to the current row. A caller may skip that row. A terminal error is reported by `Err` and does not invalidate values already decoded. Choose deliberately whether to return the prefix. Always close early exits before reusing a transaction.
- `Command` uses `Exec` and returns the driver's `sql.Result`. The caller decides whether zero or multiple affected rows are expected. Use `One` or `Many` for returned data. A decode error alone cannot undo a standalone write.
- `Privileged` explicitly marks an administrative `Command` or parameterless `Script`. Outside a caller transaction the adapter begins and commits one transaction. A script runs through the migration executor, so embedded transaction control fails and successful scripts return a nil result. Keep scripts to trusted PostgreSQL commands permitted in a transactional PL/pgSQL block. Use the verified migration runner for versioned history.
- Native templates support one ordinary SQL statement. Use standard-conforming strings and bind complex literals. The command checks catch accidental batches and transaction control. They are not a SQL sandbox. Use restricted database roles and read-only transactions for read-only access. A result shape alone cannot prevent a write in a CTE.

Use `errors.Is` for cancellation, deadlines and no rows, and `errors.As` for driver errors and SQLSTATE. Roll back failed transactions. `postgres.Commit` preserves the cause and marks unconfirmed outcomes with `ErrCommitUnknown`. Reconcile by a durable operation key before attempting a retry. The application remains responsible for idempotency and external delivery.

`WithStatementObserver` receives the ID, adapter, elapsed time, outcome and sanitized SQLSTATE synchronously. Finish the scan or close the stream to emit the event. An observed operation can succeed and its enclosing transaction still roll back. Avoid logging unwrapped errors, templates, arguments and row data.

## Support

| Capability | PostgreSQL 17 and 19 | Other adapters, including memory |
| --- | --- | --- |
| Native commands, returned rows, streams and privileged scripts | Supported with the bindings above | Not offered |
| [Locked reads, streaming and independent existence checks](./transactional-reads.md) | Supported | Not offered |
| [Partial inserts, bounded source projections and binary guarded writes](./transactional-writes.md) | Supported | Not offered |
| [Event evidence](./transactional-reads.md#read-event-evidence), [advisory locks, readiness and transaction time](./transactional-writes.md) | Supported | Not offered |

These operations are optional PostgreSQL APIs. Existing repository interfaces, event feed watermarks, schema inspection and migration history remain unchanged.
