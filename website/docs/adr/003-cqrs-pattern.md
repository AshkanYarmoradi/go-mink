---
title: "ADR-003: CQRS Pattern Implementation"
sidebar_position: 3
---

# ADR-003: CQRS Pattern Implementation

| Status | Date | Deciders |
|--------|------|----------|
| Accepted | 2024-02-01 | Core Team |

## Context

Event sourcing naturally leads to a separation between how we write data (append events) and how we read data (query projections). This separation aligns with the Command Query Responsibility Segregation (CQRS) pattern.

Key challenges we face:

1. **Query Performance**: Replaying events for every query is expensive
2. **Query Flexibility**: Different read use cases need different data shapes
3. **Scalability**: Read and write workloads have different characteristics
4. **Consistency**: Need to balance consistency with performance

We need to decide how strictly to implement CQRS and what abstractions to provide.

## Decision

We will implement **CQRS** with clear separation between command and query sides:

### Command Side (Write Model)

```
┌─────────────────────────────────────────────────────────────┐
│                      COMMAND SIDE                           │
│                                                             │
│  Command ──▶ Command Bus ──▶ Handler ──▶ Aggregate ──▶ Events
│                  │                                          │
│                  ▼                                          │
│            Middleware                                       │
│         (Validation, Auth)                                  │
└─────────────────────────────────────────────────────────────┘
```

**Characteristics**:
- Optimized for consistency
- Domain logic in aggregates
- Validation runs when installed as middleware
- Atomicity applies to one adapter append, separate from read-model updates

### Query Side (Read Model)

```
┌─────────────────────────────────────────────────────────────┐
│                      QUERY SIDE                             │
│                                                             │
│  Events ──▶ Projection Engine ──▶ Read Models ──▶ Queries   │
│                                                             │
│  ┌─────────────┐  ┌─────────────┐  ┌─────────────┐         │
│  │   Inline    │  │    Async    │  │    Live     │         │
│  │ (Immediate) │  │ (Background)│  │ (Real-time) │         │
│  └─────────────┘  └─────────────┘  └─────────────┘         │
└─────────────────────────────────────────────────────────────┘
```

**Characteristics**:
- Optimized for query performance
- Multiple views of same data
- Denormalized for specific use cases
- Eventually consistent (configurable)

### Implementation

The application registers a command handler that invokes domain methods,
calls `store.SaveAggregate(ctx, order)` and returns
`mink.NewSuccessResult(order.AggregateID(), order.Version())` after a successful
save. `SaveAggregate` returns an error. Application code chooses how to
translate that error for callers.

A projection reads stored events and updates a view. For example, a query
side that receives a `mink.ReadModelRepository[OrderSummary]` can filter
without constructing an aggregate.

```go
query := mink.NewQuery().
    Where("CustomerID", mink.FilterOpEq, customerID).
    Where("Status", mink.FilterOpEq, "Pending").
    Build()
orders, err := orderRepo.Find(ctx, query)
```

Include the verified tenant and other access controls when the repository
is shared across principals.

## Consequences

### Positive

1. **Performance Optimization**: Each side optimized for its purpose
2. **Scalability**: Can scale read and write independently
3. **Flexibility**: Multiple read models for different use cases
4. **Simplicity**: Clear boundaries between concerns
5. **Testing**: Can test command and query sides independently

### Negative

1. **Eventual Consistency**: Queries may return stale data
2. **Complexity**: More moving parts than simple CRUD
3. **Duplication**: Data exists in events and projections
4. **Synchronization**: Must keep projections up to date

### Neutral

1. **Learning Curve**: Teams need to understand CQRS concepts
2. **Tooling**: Need projection management tools

## Design Decisions

### 1. Commands Return Results, Not Entities

The built-in aggregate handler returns an ID and version on success.
`CommandResult` also carries `Success`, `Data` and `Error`. Keeping read models
outside the handler lets consumers choose their own query shape. A returned
stream version alone cannot demonstrate that a projection has caught up.

### 2. Queries Use Dedicated Repositories

A projection can write multiple views from the same feed. The application
supplies filters and controls when to rebuild. Historical event queries
and command-side replay still use the event store directly.

### 3. Projection Consistency Levels

| Type | Delivery | Limitation |
| --- | --- | --- |
| Inline | Explicit synchronous call | No shared transaction with a normal append |
| Async | Background polling | Read lag and possible replay |
| Live | Explicit notification | No durable replay |

See [ADR-005](projection-types) for the execution boundaries.

## Alternatives Considered

### Alternative 1: No CQRS (Event Sourcing Only)

**Description**: Use event sourcing without separate read models.

**Rejected because**:
- Query performance degrades with event count
- Forces single data model for all use cases
- Doesn't leverage event sourcing benefits fully

### Alternative 2: Full CQRS with Separate Databases

**Description**: Completely separate databases for read and write.

**Rejected because**:
- Adds infrastructure complexity
- Overkill for many use cases
- Can be added later if needed

### Alternative 3: Synchronous Projections Only

**Description**: All projections updated in same transaction.

**Rejected because**:
- Reduces write throughput
- Limits scalability
- Some projections don't need strong consistency

## References

- [CQRS by Martin Fowler](https://martinfowler.com/bliki/CQRS.html)
- [CQRS Documents by Greg Young](https://cqrs.files.wordpress.com/2010/11/cqrs_documents.pdf)
- [Microsoft CQRS Pattern](https://docs.microsoft.com/en-us/azure/architecture/patterns/cqrs)
