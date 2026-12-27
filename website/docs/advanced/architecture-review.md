---
title: Architecture review and adapter readiness
description: Reproduced data integrity issues, package boundaries and acceptance tests for the next storage backend.
---

# Architecture review and adapter readiness

This review covers the [v1.1.39 implementation](https://github.com/AshkanYarmoradi/go-mink/tree/v1.1.39).
The core stream interface is a viable starting point for another backend.
**Do not claim interchangeable feeds, repositories, workflow delivery or CLI support on the strength of that interface.**
The most consequential gaps are observable on today's adapters.

The review compared production imports and Go method sets, traced the callers of
storage capabilities and exercised isolated fixtures on Go 1.27.5 and PostgreSQL
17.12. The results below distinguish reproduced behavior from conclusions drawn
from the code. Each proposed change needs its own regression test. The review
does not certify deployments, external providers or unimplemented databases.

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

- **Today** use single-ID operations only with one independently unique, mapped identifier. For a composite key use an operation with explicit keys or a predicate matching the entire key. Do not rely on a tenant component being included automatically.
- **Fix** validate key shape before each single-ID read, update, delete and upsert on both repository handles. Reject ambiguous shapes before executing SQL. Test that both rows remain intact after rejection. Preserve the explicit composite conflict paths.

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

- **Today** stop consumers and coordinate writers and maintenance before in-place rewrites. Reconcile already processed positions and rebuild affected projections from a verified point. An inventory scan serves a different purpose from delivery.
- **Fix** prove that no committed event can become newly eligible behind the cursor. Keep delivery evidence independent of mutable row versions. Test reversed commit order across streams, aborted allocations, rewrites and unrelated long transactions with synchronized sessions.

### Saga resume uses the next position with an exclusive cursor

**Reproduced at the memory subscription boundary.** Start a manager with one
event at position 1, wait for `Position()` to advance and stop it. Its position
is 2. Append positions 2 and 3. Passing that position to `SubscribeAll` as
[Start does](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/saga_manager.go#L430-L493)
delivers 3 first. The probe exercised the subscription handoff directly. Both
[the memory adapter](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/adapters/memory/memory.go#L498-L548)
and PostgreSQL read **after** the supplied position.

- **Today** reconcile workflows after interruptions and make downstream commands idempotent. Inspect the origin of any saved position before using it again.
- **Fix** record the last successfully handled position. Test stop, append and restart on both adapters with contiguous and noncontiguous positions. Specify how to recognize old next-position cursors. [Per-saga errors](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/saga_manager.go#L681-L705) also need an explicit retry or durable failure decision before advancing.

### Memory filters can select the wrong integer

**Reproduced across adapters.** Store two rows whose `int64` values are
9007199254740992 and 9007199254740993. For an equality filter on the first
value, `DeleteMany` removed two rows in memory and one on PostgreSQL.
[Ordinary comparison](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/repository.go#L983-L1043)
converts integers to floating point. Guarded assignments take another path.

- **Today** verify critical predicates against the destination engine. The memory repository also retains pointers on insert and performs shallow copies. Reusing nested maps or slices can change observed state without an update.
- **Fix** share exact numeric comparison rules across ordinary matching and sorting, including signed/unsigned boundaries. Test destructive predicates and aliasing separately. Document ownership before changing copy semantics.

## Failure paths identified by inspection

| Area | Evidence and consequence | Next acceptance test |
|---|---|---|
| Event preparation | [Outbox writes](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/outbox.go#L198-L369) duplicate [store preparation](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/store.go#L415-L450). Serializer compatibility checks, type registration and aggregate bookkeeping can differ. Transform failures can omit a route before a transactional append begins. | Share preparation and post-commit bookkeeping. Compare routed and direct writes under incompatible serializers, first use, routing failure and a second save. Make mandatory routing fail before append. |
| Outbox ownership | [PostgreSQL](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/adapters/postgres/outbox_store.go#L236-L265) and [memory](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/adapters/memory/outbox_store.go#L116-L159) finalize by message ID. A worker finishing after reclamation can overwrite its successor. | Add an optional ownership check for success, failure and dead-letter transitions. Pause worker A, reclaim and finish with B, then resume A. Retain external idempotency even with fencing. |
| Projection progress | [Batch failure and checkpoint handling](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/projection_engine.go#L1636-L1686) can attribute an opaque failure to the last event. Skipping it can lose earlier work. A logged checkpoint failure can cause replay. | Fail the first item of a multi-item batch and the checkpoint write separately. Require either atomic batch failure or explicit applied progress before permitting a skip. Make replay safe. |
| Command results | [Handlers](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/handler.go#L111-L137) can place errors in the result. [Idempotency](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/idempotency.go#L412-L445) also decides from the returned Go error. Failure caching and replay can disagree. | Run a matrix of returned errors, embedded errors and cancellations with error caching on and off. Normalize the outcome once before persisting it. |
| Automatic schema evolution | [Fresh and existing tables](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/adapters/postgres/readmodel.go#L424-L563) can have different constraints. A missing column added with a default can remain nullable. | Compare catalog metadata on fresh and upgraded schemas. Require explicit validated migrations for changes in keys, nullability and backfills. |
| CLI composition | [CLIAdapter](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/cli/commands/adapter.go#L20-L89) combines seven interfaces and hard-codes driver selection. Implementing a stream store does not enable CLI inspection. | Keep command dependencies small. Test a read-only backend with no DDL, a missing capability, and explicit refusal before any write. |
| Observability | [Metrics](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/middleware/metrics/metrics.go#L483-L662) exposes a subscription interface even when the inner store cannot subscribe. [Tracing](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/middleware/tracing/tracing.go#L279-L425) forwards only the basic event log. Both hide `OutboxAppender` and `JSONDataAdapter`. A wrapped PostgreSQL store can fall back to separate scheduling and lose early format checks. | Run conformance tests on the deployed wrapper stack. Assert required capabilities at startup. Instrument the calls without silently changing supported methods. |
| Health checks | [WithHealthCheck](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/adapters/postgres/postgres.go#L164-L211) starts work while applying options, before final validation. An invalid interval can reach `time.NewTicker` in a goroutine. | Validate once before starting workers. Test invalid configuration, repeated options, failed construction and shutdown. |
| Database lifetime | [NewAdapterWithDB](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/adapters/postgres/postgres.go#L188-L220) accepts a pool and [Close](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/adapters/postgres/postgres.go#L695-L702) closes it. Sharing the handle can stop other services. | Document ownership at construction, cover two consumers and design any borrowing option additively. |

### Additional workflow checks

- [CLI pause and resume](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/cli/commands/projection.go#L218-L252) change a [checkpoint status](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/adapters/postgres/postgres.go#L1127-L1147). [Running workers](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/projection_engine.go#L634-L681) have separate in-process flags. An operator cannot rely on a successful CLI pause to stop mutations during a rebuild. Test two running instances and require explicit confirmation of quiescence before maintenance.
- [Saga timeouts](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/saga_manager.go#L515-L556) select stale running sagas, then reload them under a local lock. Recheck both status and the cutoff before compensation. Test two managers and a state refresh between selection and dispatch.
- [Command dispatch](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/bus.go#L77-L90) evaluates an application method while holding a read lock. Resolve the command type before taking the lock. Test a panicking implementation and verify that later registration still completes.
- [Driver error mapping](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/adapters/postgres/errors_map.go#L51-L62) recognizes unique violations by SQLSTATE. Before extending the event schema, distinguish conflicts on stream identity and stream version from unrelated unique constraints. Test that the original driver error remains inspectable.

## Package and file ownership

A developer should be able to predict where an operation lives. The import
graph is mostly directional. The production root imports the shared storage
contracts, encryption contracts and an internal read-model helper. The
PostgreSQL package imports the root for application-facing types. Moving
its SQL builders into the root would reverse that boundary.

| Current location | Judgment and recommended placement |
|---|---|
| `adapters/adapter.go` | Keep the stable import path. Separate the stream primitives, workflow stores, subject operations and CLI inspection types into focused files within the same package. `audit.go` and `inventory.go` already provide a pattern. |
| `adapters/{memory,postgres}` | Keep their engines separate. Split the inspection, projection management and migration methods out of the large adapter files. Keep backend-specific SQL, row locking, statements, diagnostics, administration and tests beside their driver. |
| `repository.go` and `backfill_memory.go` | Memory behavior currently shares the root with the public repository contract. First separate implementation files within `mink`, then consider a private shared package. Moving public types directly into `adapters/memory` risks import cycles and source breaks. |
| `cli/commands/projection.go` | [Stream commands](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/cli/commands/projection.go#L254) are also defined here. Move them into `stream.go` in the same package. Keep `events.go` for the global feed. |
| `cli/commands/schema.go` | [Setup failures](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/cli/commands/schema.go#L145-L182) can fall back to PostgreSQL DDL. Keep offline generation explicit and dialect-specific. A future driver's connection error must not silently produce a different engine's schema. |
| `testing/containers` | The helpers connect to existing services. [SetupMinkSchema](https://github.com/AshkanYarmoradi/go-mink/blob/v1.1.39/testing/containers/containers.go#L598) creates a simplified layout using unqualified names. Use the actual adapter's initialization on an isolated schema for contract tests. |
| `mink.go` and `cmd/mink/main.go` | Default build labels differ from the module tag. For reproducible incident reports use `go list -m go-mink.dev` in the application and record any replace directive. Test release metadata in packaged binaries. |

The most valuable first refactor is to share **event preparation and result
handling** between routed and ordinary writes. It removes two observable
behaviors for one public action. File moves can then be separate, reviewable
changes. A new database should not force changes to the root, application
domain types, existing driver interfaces or CLI commands unrelated to its
features.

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

**Repair mismatched contracts before moving packages.** The root and adapter
subscription interfaces differ in option and event types. The two-method
checkpoint contract cannot satisfy the four-method projection consumer.
Use one internal bridge for legacy feeds and explicit checkpoint reader,
writer and management dependencies. Keep existing exports working. A large
directory move would change import paths without correcting these behaviors.

**Separate policy from mechanics.** Applications own authorization, domain
eligibility, retention periods, verification queries and how to reconcile
external effects. Library code can enforce version checks, ownership and
transaction boundaries. Keep provider clients, publishers and instrumentation
outside the core. Metrics and logs must remain observation mechanisms, with
errors and cancellation still visible to callers.

## Verification order

1. Turn each reproduced failure into a regression test with a behavior fix. Prioritize multi-row mutations and skipped events before scaling the corresponding paths.
2. Run the core contract and the optional suites against both existing implementations. Keep engine-specific tests for transaction rollback, real locking and recovery.
3. Prototype a new engine with stream append and replay only. Require a written support matrix and real-engine results before adding a feed, repository or CLI. Publish the exact server version, topology, isolation settings and skipped checks.
4. Revisit duplicated validation and file placement after the tests protect behavior. Use the [package map](/docs/getting-started/architecture) for ownership. Retain historical decision records with their original status.
