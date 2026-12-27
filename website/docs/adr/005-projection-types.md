---
title: "ADR-005: Three Projection Types"
sidebar_position: 5
---

# ADR-005: Three Projection Types

| Status | Date | Deciders |
|--------|------|----------|
| Accepted | 2024-03-01 | Core Team |

## Context

Projections transform event streams into read models. Different use cases have different consistency and performance requirements:

1. **Financial Systems**: Need strong consistency (balance must be accurate)
2. **Reports/Analytics**: Can tolerate delay (eventual consistency is fine)
3. **Dashboards**: Need real-time updates (live notifications)

A one-size-fits-all projection approach forces unnecessary trade-offs.

## Decision

Keep three delivery modes because synchronous work, durable progress and
best-effort notifications have different failure policies. The public
interfaces in `projection.go` describe callback shape. The engine's entry
points determine delivery and transaction ownership.

### 1. Inline Projections (Synchronous)

`ProcessInlineProjections(ctx, events)` invokes registered
`Apply(ctx, storedEvent)` callbacks in the caller's goroutine. The first
error stops processing. Neither `Append` nor `SaveAggregate` calls the engine
automatically. The callback has no transaction parameter. A successful
append remains committed if a subsequent inline call fails. Keep write-side
invariants on the aggregate or use an explicitly shared transaction where
the storage API supports one.

### 2. Async Projections (Background)

The engine polls the adapter feed, filters by event type and invokes
`ApplyBatch`. Return `mink.ErrNotImplemented` to request sequential `Apply`.
The engine saves progress separately from the projection's writes. Make
each write idempotent and design for duplicate deliveries after a partial
batch or a restart. Choose a retry and poison-event policy explicitly.

### 3. Live Projections (Real-time)

The application calls `NotifyLiveProjections`. Running workers receive
events via their channels and invoke `OnEvent`. Stopped workers can miss
notifications. A dashboard should reload authoritative state after a gap.

### Comparison

| Mode | Trigger | Failure recovery |
| --- | --- | --- |
| Inline | Application call | Caller reconciles prior effects |
| Async | Background feed reader | Replay using durable checkpoints |
| Live | Application notification | Refresh from a durable view |

## Consequences

### Positive

1. **Right Tool for Job**: Choose consistency level per use case
2. **Performance Optimization**: Async projections don't slow writes
3. **Real-time Capability**: Live projections enable dashboards
4. **Clear Semantics**: Explicit consistency expectations
5. **Scalability**: Async projections can scale independently

### Negative

1. **Complexity**: Three types to understand and manage
2. **Consistency Confusion**: Developers must choose correctly
3. **Testing Variety**: Need to test each projection type

### Neutral

1. **Migration**: Can change projection types if needs change
2. **Monitoring**: Each type needs different monitoring

## Implementation Details

### Projection Engine

Register projections with `RegisterInline`, `RegisterAsync` or `RegisterLive`
and check each returned error. Start the engine with `Start(ctx)` and drain
it with `Stop(ctx)`. A matching projection receives a `StoredEvent`. The
engine runs field decryption where configured. Use `ProcessStoredEvent`
for application-level version transformation and deserialization.

### Checkpoint Management

Pass `WithCheckpointStore` to persist progress by projection name. The
checkpoint is the last scanned global position, including events excluded
by the projection filter. If a checkpoint write fails, the worker keeps its
previous position and retries the pending write before processing more events.
By default three consecutive failed attempts fault the worker. Restart it
after recovery or configure `AsyncOptions.RestartPolicy` for automatic restart.
A restart before the write succeeds can replay work. Make handlers idempotent
and coordinate ownership separately when running multiple workers.

### Rebuild Support

`Rebuild(ctx, name, opts...)` operates on a registered async projection.
Coordinate other worker instances separately. Pause external writers to
the target view or rebuild into an isolated copy for a safe cutover.

## Alternatives Considered

### Alternative 1: Single Projection Type

**Description**: One projection interface for all use cases.

**Rejected because**:
- Forces compromise between consistency and performance
- No real-time capability
- Overly complex configuration

### Alternative 2: Configurable Consistency per Event

**Description**: Configure consistency at event level.

**Rejected because**:
- Too granular
- Hard to reason about
- Complicates projection logic

### Alternative 3: External Projection Service

**Description**: Run projections in separate service.

**Rejected because**:
- Adds deployment complexity
- Network latency for inline projections
- Can be added later if needed

## References

- [Marten Projections](https://martendb.io/events/projections/)
- [EventStoreDB Projections](https://developers.eventstore.com/server/v21.10/projections.html)
- [Axon Query Update Emitter](https://docs.axoniq.io/reference-guide/axon-framework/queries/query-dispatchers)
