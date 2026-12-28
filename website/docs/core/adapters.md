---
title: Adapters
sidebar_position: 6
---

# Adapter System

Go-mink ships a durable PostgreSQL adapter and an in-process memory adapter.
Choose the event store first. Then select the separate stores and repositories
your application needs. To implement another backend, follow the
[adapter guide](/docs/guide/implementing-an-adapter). The
[architecture review](/docs/advanced/architecture-review) describes known
differences in delivery, transactions and failure handling.

## Design Philosophy

The application owns the domain model, routing policy and database configuration.
The root `mink` package serializes domain events, prepares their metadata and
runs the replay pipeline. An event adapter sees records, versions and storage
operations. It owns the atomic write, storage-specific errors and ordering of
reads. A change to a PostgreSQL query belongs in `adapters/postgres`. A change
to the meaning of an expected version must work in every backend.

## Adapter Interfaces

Use `go-mink.dev/adapters` for the persistence contracts. Pass the implementation
to `mink.New`. Go-mink discovers optional capabilities on the concrete value,
so an opaque wrapper embedding only `adapters.EventStoreAdapter` can hide subscriptions,
JSON requirements or atomic outbox support. Use `adapters.Resolve[T]` on the
final value. It follows the built-in metrics and tracing wrappers.

| Contract on the event adapter | PostgreSQL | Memory |
| --- | --- | --- |
| `EventStoreAdapter` | Durable streams | Process lifetime |
| `SubscriptionAdapter` and `FilteredFeedAdapter` | Polling and SQL filters | In-process channels and scans |
| `SnapshotAdapter` and `CheckpointAdapter` | Database tables | Per-adapter state |
| `mink.CheckpointStore` for the projection engine | Implemented directly | Use `memory.NewCheckpointStore()` separately |
| `EventInventoryAdapter` | Repeatable-read snapshot with optional writer exclusion | Uses the subscription fallback in the core |
| `EventRewriteAdapter` | Updates a stored event by stream and version | Replaces the stored payload and metadata |
| `ConditionalEventRewriteAdapter` | Checks JSONB payload equality during the update | Compares payload bytes under the write lock |
| `JSONDataAdapter` | Requires JSON | Accepts raw bytes |
| `OutboxAppender` | One transaction with a PostgreSQL outbox | In-process synchronization |
| `TransactionalAdapter` | Unimplemented | Unimplemented |
| `Migrator` and `HealthChecker` | Core DDL and ping | No schema required and no network probe |
| `MigrationAdapter` and `SchemaProvider` | SQL execution and schema generation | In-memory history and informational schema text, no SQL execution |
| `AtomicMigrationAdapter`, `TransactionalDDL` and `SchemaInspector` | Supported | Unsupported |
| `StreamQueryAdapter`, `ProjectionQueryAdapter` and `DiagnosticAdapter` | Database inspection | Per-instance inspection |

Pass a two-method `adapters.CheckpointAdapter` to `mink.WithCheckpointAdapter` for asynchronous polling. Rebuilds need the management methods too.
`mink.CheckpointStore` additionally requires `DeleteCheckpoint` and
`GetAllCheckpoints`. Neither backend exposes event appends through
`adapters.Transaction`. Repository transactions and the
[verified migration batch](../guide/verified-migrations.md) have separate ownership rules.

### Event Store Adapter (Implemented)

`adapters.EventStoreAdapter` has six methods. Their behavior matters as much
as their signatures.

| Method | Behavior required by callers |
| --- | --- |
| `Initialize` | Prepare the core store. Calling `mink.New` does not run schema setup. |
| `Append` | Check the expected version and append the batch together. Return records in input order with assigned IDs, versions, positions and timestamps. |
| `Load` | Return events with `Version > fromVersion` in ascending version order. Zero loads all events. A missing stream yields no events. |
| `GetStreamInfo` | Report the current version and event count. A missing stream returns an error matching `adapters.ErrStreamNotFound`. |
| `GetLastPosition` | Report the committed head, or zero when empty. A feed reader can lag behind this value. |
| `Close` | Release adapter resources. Coordinate ownership with users of any shared pool. |

See the [event store](./event-store.md) for version semantics and examples.
The adapter receives `[]adapters.EventRecord`, while `mink.EventStore.Append`
takes domain events and returns only an error. Reuse `adapters.CheckVersion`
inside the protected write. A prior check outside the transaction cannot guard
against a concurrent writer.

### Subscription Adapter (Implemented)

Implement `adapters.SubscriptionAdapter` with `LoadFromPosition`, `SubscribeAll`,
`SubscribeStream` and `SubscribeCategory`. Its channels carry
`adapters.StoredEvent`. `adapters.SubscriptionOptions` supports `BufferSize`,
`PollInterval` and `OnError`. Direct callers must cancel their context.

`mink.SubscriptionAdapter` is a separate interface with different event types
and method signatures. Catch-up, polling and `LoadEventsFromPosition` share a bridge for both forms. The saga manager requires `adapters.SubscriptionAdapter`. Use that interface for a new backend. For details on native stream
subscriptions, polling and checkpoint safety, see
[Subscriptions](./event-store.md#subscriptions).

For an exhaustive scan, `adapters.EventInventoryAdapter.WithEventInventory`
exposes a page reader valid only inside the callback. With `protectWrites`
enabled, the implementation must exclude writers until the callback returns
or reject the request. PostgreSQL takes a table lock without waiting.
The fallback for subscription-only stores checks that the scan reached the
committed head and can return `mink.ErrIncompleteInventory`. It cannot detect
an omitted intermediate position. Quiesce writers and ensure complete feed
coverage before using that fallback for key retirement.

### GDPR Erasure Sub-Interfaces (Optional)

Register stores with `mink.WithSubjectStore` using `NewAuditSubjectEraser`,
`NewSagaSubjectEraser`, `NewOutboxSubjectEraser`,
`NewIdempotencySubjectEraser` or `NewSnapshotSubjectEraser`. The bundled
stores expose the following capabilities for removing and verifying data.

| Store | Removal capability | Residual check |
| --- | --- | --- |
| Audit | `SubjectAuditActorPurger` and `SubjectAuditFootprintPurger` | `SubjectAuditCounter` |
| Sagas | `SubjectSagaFootprintPurger` | `SubjectSagaCounter` |
| Outbox | `SubjectOutboxFootprintPurger` | `SubjectOutboxCounter` |
| Idempotency | `SubjectIdempotencyFootprintPurger` | `SubjectIdempotencyCounter` |
| Snapshots | `SnapshotAdapter.DeleteSnapshot` | `SnapshotAdapter.LoadSnapshot` |

The audit, saga, outbox and idempotency erasers use exact, exclusively
owned stream IDs for resource matches. Actor matching is separate. The
snapshot eraser also deletes snapshots of shared streams in the resolved
footprint, since they are rebuildable caches. The outbox matches producing
stream IDs only. Enable `WithDerivedAggregateIDs` for audit, saga and idempotency only
when raw aggregate IDs are globally unique and cannot collide with stream
IDs. Legacy purgers using only a subject ID cannot establish that ownership.
A missing purger can cause a store to be skipped. A zero residual count
can establish a clean result only when the selector covers the store's key
scheme. An unchecked store prevents verification. See the [erasure guide](/docs/security#sibling-stores--audit-saga-snapshots-outbox-idempotency).

PostgreSQL binds identifier lists as text arrays so punctuation inside an ID
stays literal. For subject discovery, `StreamsBySubject` can fall back to a
scan when tags are malformed. A malformed row that might identify the subject
in an unresolved stream yields `*postgres.SubjectTagMalformedError`, matching
`postgres.ErrSubjectTagMalformed`.

### Subject Index (Optional)

The subject index interfaces live in `mink`. `SubjectIndexAdapter` supplies
`StreamsBySubject`, `SubjectIndexWriter` supplies `IndexSubjects` and
`SubjectIndexPurger` supplies `DeleteSubject`.

The PostgreSQL event adapter can query `$subjects` tags directly. It cannot
discover historical rows lacking those tags. Standalone indexes created by
`mink.NewMemorySubjectIndex` or `postgres.NewSubjectIndexFromAdapter` support
all three operations. Initialize the PostgreSQL index separately. Updates
through `mink.WithSubjectIndexWriter` follow the event commit, so reconcile
missing mappings before treating a separate index as complete. See the
[subject index guide](/docs/security#subject-index--backfill).

<span id="read-model-adapter-future"></span>

### Read Model Repositories

Use `mink.ReadModelRepository[T]` for common CRUD operations. Construct one
with `mink.NewInMemoryRepository[T]` or `postgres.NewPostgresRepositoryContext[T]`.
A repository has its own lifecycle. The PostgreSQL repository defaults to
schema `public` and auto-migration enabled. Configure it explicitly if your
deployment owns the schema.

Keep operations requiring a specific backend on the concrete repository.
For example, `repo.WithTx(tx)` binds a PostgreSQL repository to the caller's
`*sql.Tx`. The caller commits or rolls it back. See
[Read Models](./read-models.md) and [PostgreSQL statements](../guide/native-statements.md).

### Snapshot Adapter

`adapters.SnapshotAdapter` provides `SaveSnapshot`, `LoadSnapshot` and
`DeleteSnapshot`. Snapshots contain application-defined bytes and a stream
version. `LoadAggregate` always replays the stream. See
[Snapshots](./event-store.md#snapshots) for manual recovery.

### Outbox Adapter

`adapters.OutboxStore` manages messages. `adapters.OutboxAppender` is an
additional capability of the **event adapter**. `mink.NewEventStoreWithOutbox`
uses it when routing produces messages.

| Configuration | What happens when scheduling fails |
| --- | --- |
| PostgreSQL adapter and `*postgres.OutboxStore` sharing the same `*sql.DB` pool | The append and message inserts share a transaction and roll back together. The adapter rejects other pools and store types when there are messages. |
| Memory adapter and `memory.NewOutboxStore()` | The adapter validates the append and schedules messages under its lock before appending. A scheduling error prevents the append. The queue has its own lock and neither store survives a restart. |
| Event adapter without `OutboxAppender` | The event append commits first. A scheduling failure returns an error with the events already stored. Reconcile the stream and queue before retrying. |

Use `postgres.NewOutboxStoreFromAdapter` to bind the queue to the same pool
and schema. `ScheduleInTx` runs on the event transaction's connection. A
store configured for another database could read a different queue. The
memory adapter calls `Schedule` while it holds its write lock, so the store
must avoid calling back into the adapter.

Route filters and transforms receive independent copies of the event before
persistence. The copies omit event IDs, versions and global positions. A
filter can exclude a route. A transform error aborts the entire append before
any event or message is written.

Both bundled stores implement `adapters.FencedOutboxStore`. The processor
checks the message ID, attempt number, claim timestamp and processing status
when recording success or failure. After reclamation a stale worker receives
`adapters.ErrOutboxClaimLost`. Legacy stores and wrappers exposing only
`adapters.OutboxStore` still use message IDs alone. Upgrade all workers and
preserve the fencing interface in wrappers. Delivery can repeat after a crash,
so receivers must handle duplicates.

### Idempotency, audit and saga stores

Construct these stores separately from the event adapter. Use
`memory.NewIdempotencyStore`, `memory.NewAuditStore` and `memory.NewSagaStore`,
or their PostgreSQL counterparts `NewIdempotencyStoreFromAdapter`,
`NewAuditStoreFromAdapter` and `NewSagaStoreFromAdapter`. Initialize each
PostgreSQL store before use. Implement `adapters.SagaCorrelationTypeFinder`
when several saga types can share a correlation ID. `SagaManager` prefers
the type-scoped lookup.

`IdempotencyStore.StoreIfAbsent` must atomically claim a missing or expired
key. Both stores implement `IdempotencyReservationStore.FinalizeReservation`
to verify current ownership and expiry in the same operation as completion or
release. The fallback separates the check and write and can race a replacement.
Set `FailClosed` when a lookup or reservation failure must stop processing.
Finalization errors do not override the handler result. A reservation cannot
make external effects atomic with a command.

When upgrading, account for **every** unscoped key starting with digits and
a colon, even `123:order` and `0:|x`. Also include keys containing `:sha256:`
and shortened unscoped keys whose command names begin with digits and a colon.
Drain outstanding work and expire affected records or migrate them from trusted
original inputs with `mink.EffectiveIdempotencyKey`. Avoid mixed-version writers.

## PostgreSQL Adapter

`postgres.NewAdapter` opens a `database/sql` pool through pgx. The event schema
defaults to `mink`. Configure pool limits with `WithMaxConnections`,
`WithMaxIdleConnections`, `WithConnectionMaxLifetime` and
`WithConnectionMaxIdleTime`. Use a positive interval for `WithHealthCheck`.
`NewAdapterWithDB` takes ownership of an existing `*sql.DB`. Use
`NewAdapterWithBorrowedDB` when another component owns the pool. Closing a
borrower stops its health worker and keeps the pool available. Calls to
`Initialize`, `Migrate` and `MigrationVersion` on a closed adapter return
`postgres.ErrAdapterClosed`. Repeated health options use the final interval,
validated before worker startup.

`Initialize` runs the core schema statements in sequence, including the
[checkpoint upgrade](event-store.md#upgrading-projection-checkpoints).
It does not initialize sibling stores or run application migrations.
The adapter's
[administration functions](../guide/cli.md#go-api) cover server readiness,
standalone database creation and removal, and dumps. Transaction-local
timeouts and [consistent table copies](../guide/cli.md#consistent-table-copies)
also belong to PostgreSQL. These functions are outside the event-store contract.

## MongoDB Adapter

There is no bundled MongoDB adapter. A proposed implementation would need to
define atomic stream writes, event ordering and recovery independently of the
document shape. Implementing a document repository alone would only provide
read models.

## Redis Adapter

There is no bundled Redis adapter. An application can supply its own
`adapters.SnapshotAdapter` and call it from an explicit snapshot workflow.
Losing a snapshot must leave the event stream available for replay.

## Memory Adapter (Testing)

`memory.NewAdapter()` is useful for domain tests. Stored events are isolated
from caller mutations by copying the payload and custom metadata. The
adapter keeps the full history in memory. A direct live subscription can
drop events when the buffer fills. `adapters.SubscriptionOptions.OnError`
can receive a `*memory.SubscriptionDropError`. For repeatable catch-up tests,
page with `LoadFromPosition`. Test PostgreSQL transactions, ordering and DDL
against the actual database.

## Custom Adapter Template

Keep the store implementation in its own package. Assert only the contracts
you support. For example, the following checks compile against the shipped
PostgreSQL adapter. Substitute your concrete type in the new package.

```go
package contract_test

import (
    "go-mink.dev/adapters"
    "go-mink.dev/adapters/postgres"
)

var (
    _ adapters.EventStoreAdapter   = (*postgres.PostgresAdapter)(nil)
    _ adapters.SubscriptionAdapter = (*postgres.PostgresAdapter)(nil)
    _ adapters.OutboxAppender      = (*postgres.PostgresAdapter)(nil)
)
```

An interface assertion checks method signatures. Run
`adaptertest.AssertEventStore(t, store)` from `go-mink.dev/testing/adaptertest`
against an initialized, isolated and empty backend. Your test owns cleanup.
Exercise partial batch failure, canceled reads, out-of-order commits and
restart from a checkpoint against the actual engine. Include unsupported
capabilities in tests, especially when wrapping another adapter.

## Configuration

The Go API takes a concrete implementation. The CLI has its own driver
selection. Adding a Go package does not register a CLI driver.

```go
package storage

import (
    "context"

    "go-mink.dev"
    "go-mink.dev/adapters/postgres"
)

func Open(ctx context.Context, dsn string) (*mink.EventStore, error) {
    backend, err := postgres.NewAdapter(dsn, postgres.WithSchema("events"))
    if err != nil {
        return nil, err
    }
    store := mink.New(backend, mink.WithStrictReplay())
    if err := store.Initialize(ctx); err != nil {
        _ = store.Close()
        return nil, err
    }
    return store, nil
}
```

The caller registers domain events and closes the store after its workers stop.

---

Next: [API Design →](/docs/advanced/api-design)
