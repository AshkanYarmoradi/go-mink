---
title: "ADR-006: Optimistic Concurrency Control"
sidebar_position: 6
---

# ADR-006: Optimistic Concurrency Control

| Status | Date | Deciders |
|--------|------|----------|
| Accepted | 2024-01-15 | Core Team |

## Context

Two workers load version 1 of an order and both decide to reserve its last
item. Appending both decisions without checking the version could violate a
domain invariant, even if each event were assigned a distinct position.

## Decision

Use the version observed by the command as a write precondition. Do the
application work outside the database lock. Make the check and the event
batch one atomic storage operation.

### Mechanism

Here `store` is a `*mink.EventStore`, `changes` is a slice of domain events
(`[]any`), and `observed` is the last persisted stream version.

```go
err := store.Append(ctx, streamID, changes, mink.ExpectVersion(observed))
```

An adapter receives the prepared records and the expected version as separate
arguments. `adapters.CheckVersion` defines the common decision rules. Each
adapter implements the storage-level synchronization that keeps those rules
valid until its write completes.

### Version Constants

- `mink.NoStream` (0) requires an absent stream.
- `mink.StreamExists` (−2) checks existence only. A missing stream yields
  `mink.ErrStreamNotFound`.
- `mink.AnyVersion` (−1) disables the version precondition. This is the
  default for `Append`.
- A positive version must match exactly. A value below −2 is invalid.

### PostgreSQL Implementation

`PostgresAdapter.appendInTx` locks an existing stream row using
`SELECT … FOR UPDATE` and checks the expected version. A missing row gives
nothing to lock. Two concurrent creators can both observe an absent stream,
so the unique `streams.stream_id` constraint resolves that race. Even an
`AnyVersion` first append can lose the race.

The adapter inserts events with consecutive versions and updates the stream
head in the same transaction. The unique `(stream_id, version)` constraint
provides a second check. The memory adapter holds its write mutex across the
check and append.

### Error Handling

Classify conflicts with `errors.Is(err, mink.ErrConcurrencyConflict)`.
The shared precondition check returns `*adapters.ConcurrencyError`, which
includes the expected and actual versions. The root `*mink.ConcurrencyError`
is a separate concrete type. PostgreSQL can also return the conflict
sentinel joined with a driver error, without a version pair. Treat the
details as optional.

```go
var conflict *adapters.ConcurrencyError
if errors.As(err, &conflict) {
    log.Printf("expected version %d, found %d",
        conflict.ExpectedVersion, conflict.ActualVersion)
}
```

### Usage in Aggregates

`EventStore.SaveAggregate` uses `agg.Version()`. Keep it at the persisted
version until the save succeeds. `AggregateBase.Apply` records a pending
event without incrementing the version. On success the store updates
`VersionSetter`, advances the embedded base's original version and clears
pending events. A version conflict leaves the pending events and in-memory
domain changes intact.

### Conflict Resolution Strategies

1. Reload a **new instance** of the aggregate. Clearing pending events alone
   leaves previous domain changes on the object.
2. Run the command against the new state. It may now fail business validation
   or yield different events.
3. Bound retries and respect cancellation. Let the application decide when
   a user needs to resolve competing changes.

A driver failure at commit may leave the outcome unknown. Reconcile against
persisted state before retrying. Repeating external effects during retries
also needs an application-level idempotency strategy.

## Consequences

### Positive

A stale decision can be rejected without holding a lock across the entire
request. The same contract works for multiple application processes sharing
a durable database.

### Negative

Competing writers can incur additional work. Short database transactions
still face lock contention and possible deadlocks.

### Neutral

Concurrency protection is per stream. Cross-stream invariants require an
additional coordination strategy.

## When to Use AnyVersion

Use it when each fact is independent of the current aggregate state, such as
an append-only diagnostic stream. Use an exact version for decisions derived
from a previous read. A successful unconditional append does not deduplicate
repeated requests.

## Alternatives Considered

### Alternative 1: Pessimistic Locking

Holding the aggregate lock throughout application work would couple connection
lifetime to business processing time.

### Alternative 2: Event Sequence Numbers

Global positions track feed progress. An unrelated stream can change the
global head without invalidating the current aggregate.

### Alternative 3: Timestamp-Based

Timestamps can tie and depend on clock precision. The stream version already
identifies the state used for a decision.

### Alternative 4: CRDTs

Automatic conflict resolution works for some data structures. The library
cannot infer whether competing business decisions can be merged.

## References

- [PostgreSQL locking and deadlocks](https://www.postgresql.org/docs/17/explicit-locking.html)
- [Event store operations](../core/event-store.md#core-operations)
