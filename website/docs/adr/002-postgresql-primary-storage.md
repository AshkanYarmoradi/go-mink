---
title: "ADR-002: PostgreSQL as Primary Storage"
sidebar_position: 2
---

# ADR-002: PostgreSQL as Primary Storage

| Status | Date | Deciders |
|--------|------|----------|
| Accepted | 2024-01-15 | Core Team |

## Context

The first durable backend needed to append an event batch atomically,
reject stale writers, load a stream in order and expose a resumable feed.
A deployment also needs familiar tooling for connection management, backup
and schema inspection.

## Decision

Use PostgreSQL as the reference durable backend. Keep the stream contract
small enough that another engine can provide it using different primitives.
Treat query builders, native SQL, advisory locks and administrative commands
as PostgreSQL functionality unless a shared capability describes their
observable behavior.

### Schema Design

The `streams` row stores the current version and category. The `events`
table stores the history. Their keys protect two different invariants.
The unique stream ID arbitrates concurrent creation. The unique pair
`(stream_id, version)` prevents duplicate versions for an existing stream.
`global_position` identifies an event row independently of stream version.

The [schema summary](../core/event-store.md#postgresql-schema) lists the
other core tables. Use `eventStoreSchemaStatements` in
`adapters/postgres/schema.go` for executable DDL. Initialize sibling
stores separately.

### Key Features Used

- Row locks serialize the short write phase for an existing stream.
- JSONB stores event payloads and metadata for inspection and filtering.
- A sequence allocates global positions. It can leave gaps after rollback
  and different streams can commit in a different order from allocation.
- PostgreSQL can include the outbox insert in the event transaction.

### Concurrency Control

`PostgresAdapter.appendInTx` first reads the stream version with
`SELECT … FOR UPDATE`. If the row is absent, it checks the creation
precondition and attempts a unique insert. It appends each event and
updates the stream version under the same transaction. The caller inside
the adapter commits after the batch, including any associated outbox rows.
See [ADR-006](/docs/adr/optimistic-concurrency) for the application behavior.

## Consequences

### Positive

A single database transaction covers each stream append and its associated
outbox inserts. The relational schema also supports independent read models
and operational inspection.

### Negative

Polling increases query load and introduces latency. Storage-specific
operations require separate testing, including row visibility, lock
contention and failure during commit. The durable adapter requires JSON
for event data.

### Neutral

A new backend can implement the core stream contract before implementing a
feed, a repository or a migration runner. Each capability needs independent
tests. The PostgreSQL schema itself is an implementation choice.

## Alternatives Considered

### Alternative 1: EventStoreDB

A dedicated event store could supply native stream and subscription
semantics. Supporting it would add another deployment model and require
mapping its expected-version and checkpoint semantics.

### Alternative 2: MongoDB

MongoDB supports [multi-document transactions](https://www.mongodb.com/docs/manual/core/transactions/)
on replica sets and sharded clusters. A future adapter must define which
documents participate in the atomic append and how to resume the
position-based API. A change-stream token alone does not implement a
numeric, exclusive global cursor. Those are design decisions for a separate
adapter.

### Alternative 3: Apache Kafka

Partition ordering and retention policies are useful for delivery. Using
a broker as the authoritative aggregate store would also require
stream-version checks and a replay strategy for retained history.

### Alternative 4: Custom File-Based Store

An embedded log would need its own crash recovery, concurrency control and
backup procedures. PostgreSQL already provides the database operations
used by the reference implementation.

## Implementation Notes

### Connection Pooling

`postgres.NewAdapter` calls `sql.Open("pgx", connStr)`. The connection
pool is a `*sql.DB`. `NewAdapterWithDB` takes ownership of an injected pool.
Use `NewAdapterWithBorrowedDB` for a pool shared with other services.
Closing a borrowing adapter leaves the pool open. See
[pool configuration](../core/adapters.md#postgresql-adapter).

### Subscription via Polling

PostgreSQL sequences can leave holes after a rollback. A transaction can
also reserve a lower position and commit after a higher one. The earlier
implementation checked each row's `xmin`. Rewrites replace that transaction ID,
and transaction order can differ from allocation order.

The adapter now acquires a transaction ID before allocating any position.
Contiguous reads need no further proof. To cross a gap, the adapter observes
a committed upper bound, takes a fresh 64-bit transaction ID on the primary,
and checks the oldest transaction in a fresh snapshot. Once that lower bound
reaches the marker, every possible earlier writer has finished. The adapter
rereads the bounded page so a late commit is included. It keeps a pending
marker across polls so newer transactions cannot move the target. An unrelated
long transaction can delay progress. A filtered query may also check whether
all underlying positions in a range are present.

These guarantees assume one primary, increasing sequence values with `CACHE 1`,
and allocation inside the writer transaction **after** it obtains its ID.
Use the adapter append APIs. External position assignment, sequence resets,
hot standby reads across gaps and moving one adapter between databases are
unsupported. Read-only transactions on the primary can obtain a marker.
See [transaction IDs and snapshots](https://www.postgresql.org/docs/17/functions-info.html#FUNCTIONS-PG-SNAPSHOT)
and [sequence caching](https://www.postgresql.org/docs/17/sql-createsequence.html).

For a complete snapshot of committed events, the separate
`EventInventoryAdapter` uses repeatable read and optionally locks the
events table against writers. Its positions must never be persisted as
subscription checkpoints.

## References

- [PostgreSQL row versions and system columns](https://www.postgresql.org/docs/17/ddl-system-columns.html)
- [Sequence allocation and rollback](https://www.postgresql.org/docs/17/functions-sequence.html)
- [Explicit locking](https://www.postgresql.org/docs/17/explicit-locking.html)
- [Adapter capabilities](../core/adapters.md#adapter-interfaces)
