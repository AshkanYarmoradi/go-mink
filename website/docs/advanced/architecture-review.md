---
title: Architecture review and adapter readiness
description: Reproduced data integrity issues, package boundaries and acceptance tests for the next storage backend.
---

# Architecture review and adapter readiness

The [v1.1.39 implementation](https://github.com/AshkanYarmoradi/go-mink/tree/v1.1.39)
is the baseline for this review. The examples below describe failures in that
version. The regression tests and upgrade instructions describe the changes
in this checkout. See the [adapter matrix](/docs/core/adapters) for the current
feature set and the [implementation guide](/docs/guide/implementing-an-adapter)
for additional backend requirements.

**Before upgrading** review saved saga positions, event consumers that ran
during rewrites, models without an explicit key, and any deployment mixing
old and new outbox processors. The changes prevent future failures. They
cannot restore previously deleted rows or replay events missed in the past.

## Data integrity findings

### Single-ID operations can address multiple rows

**Reproduced on PostgreSQL.** In a disposable, externally managed table, use
`PRIMARY KEY (site, name)`, mark both model fields `pk` and disable automatic
migration. Insert `(one, coffee)` and `(two, coffee)`. A call to
`Delete(ctx, "coffee")` succeeded and removed both rows. The
[constructor](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/adapters/postgres/readmodel.go#L261-L266)
retains the last primary column in `idIndex`. The
[delete predicate](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/adapters/postgres/readmodel.go#L1549-L1568)
uses just that column. A nonzero affected count is insufficient evidence of uniqueness.

**Resolution.** Single-ID APIs check for one mapped identifier on both the
pool and transaction paths and return `mink.ErrInvalidQuery` on ambiguous
models. Declare a primary key, configure `WithIDField`, or use the conventional
ID field. Independently validate the corresponding uniqueness constraint on
externally managed tables. For multiple columns use a complete predicate or
explicit conflict target. `TestPostgresRepository_CompositeKeyIsolation`
checks that neither row changes after rejection.

### A rewrite can leave a hole in the PostgreSQL feed

**Reproduced with two sessions.** On an empty schema, append two events in a
single stream. `LoadFromPosition(ctx, 0, 10)` returns positions 1 and 2.
In a separate transaction run `SELECT pg_current_xact_id()` and keep that
transaction open. From the other connection use `RewriteEventData` on version
1, keeping its payload unchanged. A poll from zero now returns only 2.
Roll back the held transaction. Polling after 2 returns no events, while a
fresh poll from zero again returns both.

[The feed filter](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/adapters/postgres/subscription.go#L136-L169)
checks each row's `xmin`. [A rewrite](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/adapters/postgres/rewrite.go)
creates a new row version with a new transaction ID. PostgreSQL documents
[what xmin identifies](https://www.postgresql.org/docs/17/ddl-system-columns.html).
An older visible row with a higher position can pass the filter while its
predecessor fails it. A maximum visible position cannot serve as a safe checkpoint.
Legitimate [sequence gaps](https://www.postgresql.org/docs/17/functions-sequence.html)
also make waiting for every integer unsafe.

**Resolution.** The delivery path now checks positions independently of
mutable payloads. [ADR-002](/docs/adr/postgresql-primary-storage#subscription-via-polling)
explains transaction ID ordering, sequence settings and the primary-only
requirement for crossing gaps. `TestFeedRewriteWithPinnedTransaction`,
`TestFeedReverseXIDAndPositionOrder` and
`TestFeedSettlesRolledBackGapDuringNewWrites` cover rewrites, independent sessions,
and progress after rollback. Reconcile historical consumers from a verified
checkpoint. A rewrite at an already delivered position is not a new event.

### Saga resume uses the next position with an exclusive cursor

**Reproduced at the memory subscription boundary.** Start a manager with one
event at position 1, wait for `Position()` to advance and stop it. Its position
is 2. Append positions 2 and 3. Passing that position to `SubscribeAll` as
[Start does](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/saga_manager.go#L430-L493)
delivers 3 first. The probe exercised the subscription handoff directly. Both
[the memory adapter](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/adapters/memory/memory.go#L498-L548)
and PostgreSQL read **after** the supplied position.

**Resolution.** The manager now records the last successfully handled position.
Unresolved processing errors return to the caller with progress preserved.
`TestSagaManager_ResumeMemory` and `TestSagaManager_ResumePostgres` stop the
manager and verify recovery, including noncontiguous positions. If you saved
an old manager's **next** position externally, subtract one for a nonzero
value before using it as an exclusive cursor. Leave ordinary last-processed
checkpoints unchanged. Reconcile already skipped work and make commands
idempotent before replay.

### Memory filters can select the wrong integer

**Reproduced across adapters.** Store two rows whose `int64` values are
9007199254740992 and 9007199254740993. For an equality filter on the first
value, `DeleteMany` removed two rows in memory and one on PostgreSQL.
[Ordinary comparison](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/repository.go#L983-L1043)
converts integers to floating point. Guarded assignments take another path.

**Resolution.** Equality, ordering and guarded comparisons preserve integer
precision, including signed and unsigned boundaries. See
`TestCompareOrderedNumericBoundaries` and `TestInMemoryRepository_ExactIntegerQueries`.
Memory repositories copy the model and detach top-level pointers, slices
and maps. Treat deeper references as immutable. See
`TestInMemoryRepository_SnapshotOwnership`.

## Workflow and adapter corrections

| Baseline finding | Behavior in this checkout | Regression coverage |
|---|---|---|
| Routed event writes drifted from ordinary writes | Both paths share serializer checks, type registration and post-commit aggregate tracking. Route transformation errors stop the append. PostgreSQL requires an outbox using the same pool. | `TestOutboxUsesEventStorePipeline`, `TestOutboxRoutingBeforeWrite`, `TestPostgresRejectMisboundOutbox` |
| A late publisher could overwrite another claim | Both bundled stores implement `FencedOutboxStore`. The processor checks ownership when completing or failing an attempt. Upgrade all workers and require the capability on wrapped stores. Legacy methods remain ID-based. External delivery can repeat. | `TestOutboxProcessorStaleWorkerCannotFinalize`, `TestPostgresOutboxClaimReclamation` |
| Failed batches and checkpoint writes could advance progress | An opaque multi-event failure cannot skip the last event. Workers retry a failed checkpoint before continuing. A restart can replay work. Rebuild failures leave workers paused. | `TestProjectionEngine_OpaqueBatchFailureCannotSkip`, `TestProjectionEngine_RetryOnlyFailedCheckpoint` |
| CLI pause changed a database flag only | Async workers using the PostgreSQL checkpoint store observe a pause at poll boundaries. Let outstanding handlers finish and verify all replicas before maintenance. | `TestProjectionEngine_StoredPauseAcrossPostgresWorkers` |
| Timeout selection could become stale | The manager rechecks status and cutoff after reloading and reserves compensation with optimistic persistence. Reconcile a process failure during compensation before retrying external work. | `TestSagaManager_ConcurrentTimeoutClaim`, `TestSagaManager_TimeoutReloadChecksCutoffAndStatus` |
| Dispatch could strand the bus lock | The command type is resolved before taking the bus lock. | `TestCommandTypePanicDoesNotBlockBus` |
| A handler could return conflicting outcomes | A returned error takes precedence over success. Error caching covers both returned and embedded failures, including cancellation, when enabled. | `TestIdempotentCommandOutcomes` |
| Schema upgrades could lose required constraints | New columns use the same definitions as fresh tables. Adding a required column without a usable default on populated data requires a backfill. Existing key and constraint changes need explicit migrations. | `TestPostgresRepository_MigrationColumnConstraints`, `TestPostgresRepository_MigrationNeedsExplicitBackfill` |
| Every unique violation looked like a stream conflict | Only the standard stream identity and stream/version constraints are mapped during append. Inspect the wrapped driver error for any custom constraints. | `TestAppendUnrelatedUniqueConstraint` |
| Middleware hid optional operations | Use `adapters.Resolve[T]` for optional event-store operations. Transparent wrappers preserve instrumented methods when supported by the backend. Opaque wrappers expose only their own methods. | `TestInstrumentedCapabilities` |
| Health workers started during construction and pools had ambiguous ownership | The final health interval is validated before startup. Use `NewAdapterWithBorrowedDB` for a caller-owned pool. The original constructor retains ownership. | `TestPostgresHealthValidation`, `TestPostgresPoolLifetimeAndPause` |
| CLI operations required every capability | Stream, projection, event, migration and diagnostic commands check their specific dependencies. Offline schema generation selects the configured dialect explicitly. | `TestCommandRequiresOnlyItsCapability`, `TestOfflineSchemaDialect` |

## Package and file ownership

| Location | Responsibility |
|---|---|
| `adapters/adapter.go` and focused sibling files | Core stream contracts, optional workflows, inspection and migrations. Existing import paths stay valid. |
| `adapters/memory` and `adapters/postgres` | Each has its own inspection code. PostgreSQL DDL and migrations live in `schema.go`, `migration.go` and `migration_batch.go`. |
| `repository.go` and `repository_memory*.go` | The public repository contracts and their memory implementation live in separate files within the root package. This avoids an import cycle. |
| `cli/commands` | `stream.go` handles stream inspection, `events.go` the global feed and `projection.go` projection administration. The compatibility factory still offers the combined interface. |
| `testing/containers` | The fixture initializes real adapter and idempotency tables in the isolated schema. It connects to provisioned infrastructure. |
| `mink.go` and `cmd/mink/main.go` | Build labels use linker overrides or module metadata, falling back to `dev` for unversioned builds. |

## Which design choices still hold?

**Keep a narrow event log.** Stream append, exclusive replay, stream metadata,
last position and lifecycle are useful across engines. Loading all events after
a version into a slice can be expensive. Preserve that signature and add a
paged reader only when a consumer can define snapshot and cancellation boundaries.
Use the [adapter guide](/docs/guide/implementing-an-adapter) to decide which
optional capabilities to offer.

**Keep storage mechanics with the backend.** PostgreSQL statement parsing,
locking, DDL, catalog queries and administrative tools have good reasons to stay
in `adapters/postgres`. Putting every PostgreSQL function on a common adapter
would make a document store simulate SQL. The existing `MigrationQuerier` returns
`*sql.Row`, so its placement in `adapters` does not make it universal. SQL-only
contracts can remain optional. Establish an engine-independent alternative only
after comparing two real callers.

**Bridge existing contracts.** Catch-up, polling and position reads share a
conversion path. New backends should implement `adapters.SubscriptionAdapter`.
Use `WithCheckpointAdapter` for basic progress, and supply the full
`CheckpointStore` for management and rebuild operations.

**Separate policy from mechanics.** Applications own authorization, domain
eligibility, retention periods, verification queries and how to reconcile
external effects. Library code can enforce version checks, ownership and
transaction boundaries. Keep provider clients, publishers and instrumentation
outside the core. Metrics and logs must remain observation mechanisms, with
errors and cancellation still visible to callers.

## Verification for another backend

Start with the [core contract](/docs/guide/implementing-an-adapter). Test
each advertised extension under its own isolation, restart and failure modes.
A passing stream suite alone is insufficient evidence for multi-document
atomicity, complete feeds, SQL projections, transactional DDL or CLI support.
No MySQL or MongoDB adapter ships with this checkout.
