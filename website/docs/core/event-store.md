---
title: Event Store
sidebar_position: 4
---

# Event Store Design

Use `mink.New(adapter, opts...)` to build an event store. The required storage
port is `adapters.EventStoreAdapter`. See [Adapters](./adapters.md) for backend
selection, initialization and pool ownership.

## Event Structure

| Representation | Role |
| --- | --- |
| Named Go value | Application input to `Append` and data applied during aggregate replay |
| `mink.EventData` | Intermediate event type, serialized bytes and metadata |
| `adapters.EventRecord` | Batch input to the storage adapter |
| `adapters.StoredEvent` | Storage result including assigned ID, stream ID, version, position and timestamp |
| `mink.StoredEvent` | Serialized event for raw reads, subscriptions and projections |
| `mink.Event` | Processed event whose `Data` holds a Go value |

Store methods accept a string stream ID. Use
`mink.NewStreamID("Order", "123").String()` for `Order-123`. Category parsing
splits on the first hyphen. Keep category names free of hyphens and supply
nonempty IDs to keep category filters consistent across backends.

**Version** counts events within a stream starting at one.
**GlobalPosition** orders events across streams. Gaps are possible and the
largest committed position can be ahead of the subscription feed.

## Core Operations

### Appending Events

This example creates a stream in memory and loads its first event. Reuse an
initialized store across requests in a service.

```go
package orders

import (
    "context"

    "go-mink.dev"
    "go-mink.dev/adapters/memory"
)

type OrderPlaced struct {
    OrderID string
}

func RoundTrip(ctx context.Context) ([]mink.Event, error) {
    store := mink.New(memory.NewAdapter(), mink.WithStrictReplay())
    defer store.Close()
    if err := store.Initialize(ctx); err != nil {
        return nil, err
    }
    store.RegisterEvents(OrderPlaced{})

    id := mink.NewStreamID("Order", "123").String()
    err := store.Append(ctx, id, []any{OrderPlaced{OrderID: "123"}},
        mink.ExpectVersion(mink.NoStream),
        mink.WithAppendMetadata(mink.Metadata{CorrelationID: "request-1"}),
    )
    if err != nil {
        return nil, err
    }
    return store.Load(ctx, id)
}
```

`Append` defaults to `mink.AnyVersion`. For a command based on existing
aggregate state, prefer `SaveAggregate` or pass an exact version.

| Expected version | Write condition | Rejected condition |
| --- | --- | --- |
| `mink.AnyVersion` (−1) | No version precondition | A concurrent first insert can still conflict |
| `mink.NoStream` (0) | Stream absent | `mink.ErrConcurrencyConflict` |
| `mink.StreamExists` (−2) | Stream present | `mink.ErrStreamNotFound` |
| Positive version | Current version equals the supplied value | `mink.ErrConcurrencyConflict` |
| Below −2 | Invalid | `mink.ErrInvalidVersion` |

The normal append path rejects an empty stream ID or batch. It prepares the
whole batch before calling the adapter. The adapter checks the expected version
inside its write boundary and assigns consecutive stream versions. The root
method returns an error only. Use `errors.Is` for conflict handling. On a
conflict, reload a **fresh** aggregate and re-evaluate the command. An uncertain
commit outcome needs reconciliation before retry.

`SaveAggregate` uses `AggregateType() + "-" + AggregateID()` and `Version()`.
Recording uncommitted changes must leave that version unchanged. A successful
save updates the version for aggregates implementing `mink.VersionSetter`,
advances the original version on `AggregateBase` and clears pending events.
An append by itself does not run inline or live projections. Use the
[projection engine](./read-models.md) explicitly.

### Loading Events

| Method on `*mink.EventStore` | Result |
| --- | --- |
| `Load(ctx, id)` | All processed events in ascending stream version |
| `LoadFrom(ctx, id, v)` | Processed events with version strictly greater than `v` |
| `LoadRaw(ctx, id, v)` | The same version range in stored form, before field decryption, upcasting and deserialization |
| `ProcessStoredEvent(ctx, stored)` | Run the configured read pipeline on one raw event |
| `GetStreamInfo(ctx, id)` | Stream metadata, or an error matching `mink.ErrStreamNotFound` |
| `LoadAggregate(ctx, agg)` | Apply stored events to a fresh aggregate with its type and ID set |

In both bundled backends a missing stream produces an empty load. Use
`GetStreamInfo` if absence must fail. `LoadAggregate` sets the version to the
number of events loaded when the aggregate supports it. A backend must return
the entire stream in order, even when it uses pagination internally.

### Subscriptions

The `EventStore` methods return a `mink.Subscription`. Consume `Events()`,
check `Err()` after the channel closes and call `Close()` when finished.
Cancel the parent context to interrupt in-flight work. Receive errors can
surface asynchronously, including `mink.ErrSubscriptionNotSupported` on the
catch-up path.

| Method | Exclusive cursor | Execution |
| --- | --- | --- |
| `SubscribeAll(ctx, position)` | Global position | Catch up through `LoadFromPosition` and poll for new rows |
| `SubscribeCategory(ctx, category, position)` | Global position | Same catch-up with a Go category filter |
| `SubscribeStream(ctx, id, version)` | Stream version | Prefer the adapter's stream subscription, otherwise try filtered global catch-up |

Subscriptions deliver `mink.StoredEvent` values. Configured field decryption
runs before application filtering. The payload retains its stored schema
version. To change the default options, start from
`mink.DefaultSubscriptionOptions()` and update the fields you need. The
stream bridge forwards only the buffer size to the native adapter and applies
the filter in Go. Adapter retry policies can therefore differ.

For durable consumers, persist progress only after handling each event and
make handlers safe to repeat. The memory adapter's live channels may drop
events under pressure. PostgreSQL polls for updates. No subscription call
automatically checkpoints application work.

### Filtered feed reads

`LoadEventsFromPosition(ctx, after, limit)` requires
`adapters.SubscriptionAdapter`. `LoadEventsFromPositionFiltered` checks the
separate `adapters.FilteredFeedAdapter` capability, even for an empty filter.
Unsupported calls return `mink.ErrSubscriptionNotSupported` or
`mink.ErrFilteredFeedNotSupported` respectively.

```go
batch, err := store.LoadEventsFromPositionFiltered(ctx, after, 100, mink.FeedFilter{
    EventTypes: []string{"OrderPlaced", "OrderShipped"},
    Category:   "Order",
})
```

Both operations return raw events with `GlobalPosition > after`, ascending.
A nonpositive limit defaults to 1,000 in both adapters. Filters combine
`EventTypes`, `StreamIDs` and the literal category prefix with AND. Multiple
values on one axis match any listed value. PostgreSQL pushes these predicates
into SQL. Memory scans its log. Project a read model for payload queries.

:::warning Delivery and inventory serve different purposes
PostgreSQL returns a consecutive committed page directly. Before crossing a
position gap, the adapter checks whether a lower position can still commit.
A poll may return a short or empty page while older transactions finish.
Always resume after the last delivered position. Never checkpoint an inventory
scan or the maximum from `GetLastPosition`.

Use a primary, the default ascending sequence with `CACHE 1` and the adapter's
append path. Never preallocate, reset or reuse positions. A payload rewrite
preserves the position. It cannot notify a reader that already passed it.
Reconcile previously affected cursors after upgrading from v1.1.39. See
[ADR-002](/docs/adr/postgresql-primary-storage#subscription-via-polling).
:::

## PostgreSQL Schema

`postgres.NewAdapter` defaults to schema `mink`. `Initialize` calls `Migrate`
and creates the following core objects. The implementation and generated DDL
share `eventStoreSchemaStatements` in `adapters/postgres/schema.go`.

| Table | Stored state |
| --- | --- |
| `streams` | Unique stream ID, category, current version and timestamps |
| `events` | `BIGSERIAL` position primary key, unique stream/version pair, event UUID, type, JSONB data and metadata, timestamp |
| `snapshots` | One row per stream with its version and `BYTEA` data |
| `checkpoints` | Projection name, position, status and update time |

Initialize optional outbox, saga, idempotency, audit and standalone subject
index stores separately. Use [schema inspection](../guide/schema-inspection.md)
to check deployed objects. Creating missing tables does not reconcile existing
columns with current definitions.

## Serialization

The default JSON serializer derives the stored name from the Go type. Register
each event before loading history, including in workers that never write.
An unregistered JSON object becomes a `map[string]any`. A type switch in
`ApplyEvent` can silently ignore it. `mink.WithStrictReplay()` makes
`LoadAggregate` fail on an unresolved type. `WithAutoRegisterOnAppend` can
help within a single process, but cannot register old events on a cold start.
See [ADR-007](/docs/adr/json-serialization) for compatibility rules.

The PostgreSQL event table requires JSON. A binary serializer that reports
its format triggers `mink.ErrBinarySerializerUnsupported` on `Append` and
`SaveAggregate` before an attempted write. Use JSON with PostgreSQL and
with field encryption. [Outbox writes](/docs/advanced/advanced-patterns#outbox-pattern)
share the same validation, event registration and preparation. A failed
route transform prevents the entire batch from being stored.

## Metadata

`mink.WithAppendMetadata` sets correlation, causation, user, tenant and
custom fields for the batch. Set these deliberately at the application
boundary. A tenant ID in metadata alone does not isolate a stream.

Before storage the core sanitizes reserved metadata, applies schema-version
and subject-tag policies, encrypts configured JSON fields and checks the final
payload against `WithMaxEventSize` when configured. On processed reads the
order is decryption, upcasting, then deserialization. The
[security guide](/docs/security) covers the metadata policies and administrative
rewrite exception.

## Snapshots

`adapters.SnapshotAdapter` stores bytes at a stream version. Both bundled
adapters replace the current snapshot on save, even if the supplied version
is older. Serialize snapshot writers for each stream. A missing snapshot
returns `nil, nil`.

For manual recovery, validate and restore the snapshot using application
code, then call `LoadFrom(ctx, id, snapshot.Version)` and apply the remaining
events in order. Set the aggregate's version to the last applied version.
If a snapshot is missing or incompatible, replay from the beginning with a
fresh aggregate. `LoadAggregate` does not consult the snapshot table.
Snapshot data is outside the event field-encryption pipeline.

---

Next: [Read Models →](./read-models.md)
