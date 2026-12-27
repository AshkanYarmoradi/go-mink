---
title: "ADR-001: Event Sourcing as Core Pattern"
sidebar_position: 1
---

# ADR-001: Event Sourcing as Core Pattern

| Status | Date | Deciders |
|--------|------|----------|
| Accepted | 2024-01-15 | Core Team |

## Context

A state row can answer how many items an order contains. It cannot by itself
explain which commands changed that quantity or let a new projection reproduce
the sequence. Event sourcing is useful when that history, concurrency checks
and replay justify maintaining a durable stream.

## Decision

Capture domain changes as facts in a stream per aggregate. Use the stream's
version to protect decisions made from previously loaded state. Persist
a batch of uncommitted changes together and rebuild state by applying the
facts in version order.

This is the write model for event-sourced aggregates. Projection checkpoints,
read models, saga state, idempotency records and outbox delivery state have
their own storage contracts and can change in place.

### Core Concepts

During normal processing, a correction is another event. Application code
validates a command and records changes. `AggregateBase.Apply` queues an
uncommitted event. During replay, `ApplyEvent` updates domain state without
enqueuing changes or repeating external effects.

Go-mink also supports an explicit administrative exception.
`EventStore.ReEncryptStreamInPlace` uses the optional
`adapters.EventRewriteAdapter` to replace stored payload and metadata while
preserving identity, stream version and global position. This can affect
concurrent [feed readers](../core/event-store.md#filtered-feed-reads).
Historical payloads can become unreadable after key retirement. Test replay
for that case before relying on it for recovery.

### Stream Organization

```text
Order-123
  1. OrderPlaced
  2. ItemAdded
  3. OrderShipped

Order-456
  1. OrderPlaced
  2. OrderCancelled
```

`SaveAggregate` derives a stream ID from the aggregate type and ID.
A different stream can independently have its own version 1. Cross-stream
readers use [global positions](../core/event-store.md#event-structure).

## Consequences

### Positive

- A projection can be rebuilt from retained events.
- Given a starting history and a command, a domain test can assert new events.
- A consumer can evolve independently of the model that produced the events.

### Negative

- Replay depends on the event types, version migrations and access to data.
- Snapshots can reduce the cost of manual recovery. They do not remove events.
- Materialized views can lag and external effects require explicit delivery
  and idempotency policies.

### Neutral

Event history records business facts. Record rejected commands and operator
actions separately when an audit trail needs them. Applications own retention
and the interpretation of historical facts.

## Alternatives Considered

### Alternative 1: Traditional ORM/CRUD

Use a current-state model for resources where only the latest value matters.
An additional journal is required if those changes must later be replayed.

### Alternative 2: Change Data Capture (CDC)

Replicating row updates can support integration. A row delta alone may omit
the business reason for a change, which the domain event records explicitly.

### Alternative 3: Event Sourcing + State Snapshots Only

Keeping only recent changes plus a snapshot bounds replay cost but makes
historical rebuilds dependent on that snapshot's shape and availability.
The shipped aggregate loader expects the full stream.

## References

- [Event Sourcing by Martin Fowler](https://martinfowler.com/eaaDev/EventSourcing.html)
- [Event store API](../core/event-store.md)
- [PostgreSQL storage](/docs/adr/postgresql-primary-storage)
