---
title: Implementing a storage adapter
description: The minimum stream API, executable contracts, capability selection and backend-specific acceptance tests.
---

# Implementing a storage adapter

Start with the six methods of [`adapters.EventStoreAdapter`](https://pkg.go.dev/go-mink.dev/adapters#EventStoreAdapter).
A working event log can support command handlers and stream replay without
a SQL dialect, a CLI integration or a generic transaction API. Ship only
capabilities for which the backend can honor the caller's guarantees.

## Start with one package

Create `adapters/<engine>` for a bundled backend or use a separate Go module.
Keep the driver, options, connection ownership, initialization and error
mapping there. Use `go-mink.dev/adapters` for stream records and errors.
Import `go-mink.dev` in that package only if implementing a root capability
such as read models. The root must remain independent of the concrete backend.

The following complete Go test uses the memory backend. Run it against a
checkout containing `testing/adaptertest`. That package was added after v1.1.39.
Replace the compile-time check and setup with the new implementation. The fixture
must be empty, isolated and disposable. The caller owns cleanup.

```go
package storage_test

import (
    "testing"

    "go-mink.dev/adapters"
    "go-mink.dev/adapters/memory"
    "go-mink.dev/testing/adaptertest"
)

var _ adapters.EventStoreAdapter = (*memory.MemoryAdapter)(nil)

func TestEventStoreContract(t *testing.T) {
    store := memory.NewAdapter()
    t.Cleanup(func() {
        if err := store.Close(); err != nil {
            t.Error(err)
        }
    })
    if err := store.Initialize(t.Context()); err != nil {
        t.Fatal(err)
    }
    adaptertest.AssertEventStore(t, store)
}
```

Run the implementations from the repository root. Set `TEST_DATABASE_URL`
to a disposable PostgreSQL instance before running the second command.
Inspect the verbose output for skipped tests. The race detector requires a
supported toolchain and platform.

```bash
go test -race -count=1 -v -run '^TestEventStoreContract$' ./adapters/memory
go test -race -count=1 -v -run '^TestEventStoreContract$' ./adapters/postgres
```

## What each method must establish

| Method | Behavior to preserve |
|---|---|
| `Initialize` | Establish required indexes and durable state before traffic. Specify required privileges and whether repeated or concurrent initialization is supported. Construction through `mink.New` does not run this step. |
| `Append` | Validate a nonempty stream ID and batch. Check the expected version against current storage and commit all records or none. Return assigned IDs, stream versions beginning at 1, timestamps and increasing global positions in input order. Preserve metadata. |
| `Load` | Return events ordered by version strictly **after** `fromVersion`. Zero replays the stream. An unknown stream returns an empty result. Caller mutation of returned buffers must not change stored history. |
| `GetStreamInfo` | Report the stream's version, count and category. Use `adapters.ExtractCategory`. Missing streams match `adapters.ErrStreamNotFound`. |
| `GetLastPosition` | Report the maximum stored global position, or zero when empty. A committed maximum can lie ahead of a safely resumable feed. |
| `Close` | Release owned resources, stop background work and document injected client lifetime. Test cancellation, concurrent shutdown and calls after close for the actual driver. |

Use `adapters.CheckVersion` for the rules. The backend still needs a lock,
a conditional write or a transaction to keep validation and mutation together.
`NoStream` (0) requires absence. `StreamExists` (-2) requires presence.
`AnyVersion` (-1) omits the precondition. A positive value must match the
current version. A missing stream with `StreamExists` is a missing-stream
error. A stale exact version or a duplicate creation is a conflict.
Other negative values are invalid.

Return errors callers can classify with `errors.Is` and preserve driver causes
for `errors.As`. Only a violated stream invariant should become a concurrency
conflict. Distinguish cancellation before writing from an ambiguous commit.
Never blindly replay external effects after a timeout.

The shared suite checks a representative JSON round trip, metadata, ordering,
exclusive offsets, input ownership, invalid and canceled writes and competing
batch writers. It cannot force every backend interleaving. Add separate
connections and synchronization hooks to force first-use races and reversed
commits. Inject a failure after writing the first record of a batch, reopen the
store after restart, and demonstrate rollback and durable recovery. Verify
driver-specific payload limits and the impact of failover on acknowledged data.

## Add a capability when a caller needs it

| Caller | Implement and prove |
|---|---|
| Binary serializer selection | Report `adapters.JSONDataAdapter` when data must be JSON. Verify direct and outbox write paths separately. |
| Snapshots | `adapters.SnapshotAdapter` with versioned round trips, replacement and deletion. Keep snapshot encoding compatible with the aggregate. |
| Async projections and sagas | `adapters.SubscriptionAdapter` with exclusive cursors, stable ordering, cancellation, restart and slow-consumer tests. Add a `mink.CheckpointStore` for projection checkpoint management. Test concurrent writers and rewrites before promising a complete feed. |
| Filtered queries | `adapters.FilteredFeedAdapter`. Check empty filters, intersections, category boundaries and limit after filtering. |
| Governance scans | `adapters.EventInventoryAdapter`. Exhaust a consistent committed snapshot. When protection is requested, exclude writers through the callback or reject the operation. The legacy feed fallback requires quiesced writers and a complete prefix. |
| Outbox | `adapters.OutboxAppender` and a compatible `adapters.OutboxStore`. Force scheduling failure and prove rollback. For stale worker rejection implement `adapters.FencedOutboxStore`. A successful database commit cannot guarantee a single delivery to an external system. |
| Idempotency, audit and sagas | Separate stores implement `adapters.IdempotencyStore`, `adapters.AuditStore` and `adapters.SagaStore`. Add `IdempotencyReservationStore` to atomically finalize or release the current reservation. Test stale owners, retention and scope isolation. |
| Read models | Implement `mink.ReadModelRepository[T]` and only the relevant optional contracts. Reuse `testing/readmodeltest`. Check field aliases, nulls, numeric boundaries, ownership of mutable values, cardinality and composite keys. |
| Schema and migrations | Declare the exact dialect and rollback boundary. `adapters.TransactionalDDL` requires a whole verified batch and journal in one rollback boundary. Its verifier takes a SQL-specific `MigrationQuerier`. |
| CLI | Extend driver validation, configuration, creation and each relevant command explicitly. Commands request a specific capability. Keep full factory compatibility separate. Refuse unavailable operations before execution. |

Call `adapters.Resolve[adapters.OutboxAppender](backend)` on the final adapter
before relying on atomic scheduling. The built-in metrics and tracing wrappers
implement `adapters.EventStoreWrapper`. Resolution preserves supported forwarding
methods and checks the underlying backend. A wrapper that enforces a policy
must expose its allowed operations directly and remain opaque. Test wrappers
on the same stack used in production. PostgreSQL atomic scheduling also
requires the same connection pool.

See the [current implementation matrix](/docs/core/adapters) and
[regression tests and upgrade notes](/docs/advanced/architecture-review).

## Backend design exercises

These are proposed acceptance designs. There is no bundled MySQL or MongoDB
implementation or tested compatibility claim for either engine.

### MySQL with InnoDB

- Use an indexed unique stream key and a unique stream/version pair. In one transaction reserve the stream, check its version, append the batch and update the head. Exercise competing inserts on an absent stream. Inspect the access plan because [InnoDB locks the index records scanned](https://dev.mysql.com/doc/refman/8.4/en/innodb-locks-set.html).
- Design delivery separately from allocation. [Auto-increment values can have gaps](https://dev.mysql.com/doc/refman/8.4/en/innodb-auto-increment-handling.html). Hold one transaction, commit a later allocation, then commit or abort the first. Verify both polling and restart.
- For a queue, test [locking reads and skipped rows](https://dev.mysql.com/doc/refman/8.4/en/innodb-locking-reads.html) with the actual isolation level, index and tie-breaker. Keep selection, leasing and reading back claims in the same transaction. Do not promise PostgreSQL's one-statement snapshot for a sequence of statements.
- [Duplicate-key updates](https://dev.mysql.com/doc/refman/8.4/en/insert-on-duplicate.html) can hit another unique key. Require a proven conflict target or refuse the operation. Many [DDL statements implicitly commit](https://dev.mysql.com/doc/refman/8.4/en/implicit-commit.html), so a journal alone cannot satisfy `TransactionalDDL`.

### MongoDB

- A [single-document conditional update](https://www.mongodb.com/docs/manual/core/write-operations-atomicity/) can compare the current version and advance one head. Separate event documents, the head, position allocation and optional outbox require a proven atomic boundary. Test a [transaction-capable topology](https://www.mongodb.com/docs/manual/core/transactions/) and use one session throughout. The [Go driver](https://www.mongodb.com/docs/drivers/go/current/crud/transactions/) restricts parallel operations in a transaction.
- Design the shard key together with the stream/version index. Check [unique-index constraints on sharded collections](https://www.mongodb.com/docs/manual/core/sharding-shard-key-indexes/). Include rollback, retry and ambiguous commit tests. Keep external calls out of retryable transactions.
- Persist a queryable numeric global position for the core API. [Change stream resume tokens](https://www.mongodb.com/docs/manual/changestreams/) depend on retained history and cannot be substituted for `uint64` positions. Use them for wakeups only after proving replay from the durable log when a token expires.
- Specify the mapping for missing fields, explicit null, numeric types and time precision. Support single-document claims only if the lease and observed fields come from the same atomic update. Decline SQL statements, relational locking and SQL migration verification unless a separate capability can genuinely meet the contract.

## Review checklist

Record the minimum server version, topology, isolation, consistency settings,
indexes, connection ownership and teardown behavior. Publish a list of supported,
unsupported and untested features with the test command and any skips.
Add [benchmarks](/docs/guide/benchmarks) after correctness tests. For future
extensions, follow Go's guidance on [consumer interfaces](https://go.dev/wiki/CodeReviewComments#interfaces)
and [evolving a public module](https://go.dev/blog/module-compatibility).
Keep implementation-only helpers [internal](https://go.dev/doc/modules/layout).
