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
`adapters/postgres/postgres.go` for executable DDL. Initialize sibling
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
pool is a `*sql.DB`. `NewAdapterWithDB` accepts a pre-existing pool.
Both forms close the pool when the adapter closes. See
[pool configuration](../core/adapters.md#postgresql-adapter).

### Subscription via Polling

Global position scans in `adapters/postgres/subscription.go` sort by
`global_position` and filter on the age of each tuple's `xmin` relative
to the snapshot's oldest active transaction. This holds back newer rows
in the concurrent append case exercised by
`TestPostgresAdapter_LoadFromPosition_SafeWatermark`. A delayed page
does not establish the end of committed history.

**Known limitation.** This is a per-row predicate, so it cannot prove that
every lower position is safe to skip. An update creates a new row version
with a new `xmin`. On PostgreSQL 17, given two committed positions 1 and 2,
holding another transaction ID open and rewriting position 1 on a separate
connection can let a read after zero return only position 2. A consumer
checkpointed at 2 then misses 1 even after the older transaction ends.
Transaction IDs and sequence positions can also be allocated in different
orders. Quiesce consumers for rewrites, allow overlapping writers to finish
and check their progress before resuming.

For a complete snapshot of committed events, the separate
`EventInventoryAdapter` uses repeatable read and optionally locks the
events table against writers. Its positions must never be persisted as
subscription checkpoints.

## References

- [PostgreSQL row versions and system columns](https://www.postgresql.org/docs/17/ddl-system-columns.html)
- [Sequence allocation and rollback](https://www.postgresql.org/docs/17/functions-sequence.html)
- [Explicit locking](https://www.postgresql.org/docs/17/explicit-locking.html)
- [Adapter capabilities](../core/adapters.md#adapter-interfaces)
