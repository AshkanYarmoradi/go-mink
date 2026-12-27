---
title: API Design
sidebar_position: 7
---

# API Design

## Core Package (`mink`)

Import `go-mink.dev` for application code. The package name is `mink`.
Storage implementations live under `go-mink.dev/adapters`. A concrete
adapter supplies persistence while the store handles serialization, event
metadata and aggregate replay. Application packages own command semantics,
authorization and the shape of each read model.

This guide follows the public entry points in v1.1.39. For exact method sets
in a checkout, use Go's generated documentation. Choose the same release
when reading the [package reference](https://pkg.go.dev/go-mink.dev).

```sh
go doc go-mink.dev.EventStore
go doc go-mink.dev/adapters.EventStoreAdapter
go doc go-mink.dev.ReadModelRepository
go doc go-mink.dev/adapters/postgres.PostgresAdapter
```

### Event Store

`mink.New(adapter, opts...)` takes an `adapters.EventStoreAdapter`.
Call `Initialize(ctx)` for a new store and close it when the application
shuts down. Treat registration and configuration as startup work.

```go
func record(ctx context.Context, adapter adapters.EventStoreAdapter, id string) error {
    store := mink.New(adapter, mink.WithStrictReplay())
    defer store.Close()
    if err := store.Initialize(ctx); err != nil {
        return err
    }
    type OrderOpened struct{ ID string }
    store.RegisterEvents(OrderOpened{})
    return store.Append(ctx, "Order-"+id, []any{OrderOpened{ID: id}},
        mink.ExpectVersion(mink.NoStream),
        mink.WithAppendMetadata(mink.Metadata{}.WithTenantID(mink.TenantIDFromContext(ctx))),
    )
}
```

The example owns the adapter. Reuse a long-lived store for repeated requests.
`Append` defaults to `AnyVersion`. Use `NoStream` to create a stream,
`StreamExists` to require one, or an exact positive version for optimistic
concurrency. [Event Store](/docs/core/event-store) covers the persistence path.

### Aggregates

Implement `Aggregate.ApplyEvent` to restore state. Embed
`mink.AggregateBase` and initialize it with
`mink.NewAggregateBase(id, aggregateType)` for identity, version and a
pending-event list. `AggregateBase.Apply` records a pending event. Domain code
applies its own state changes. Never queue a new pending event during replay.
`LoadAggregate` and `SaveAggregate` derive the stream ID from type and ID.

### Commands

Implement `CommandType() string` and `Validate() error`. A command targeting
an aggregate also supplies `AggregateID() string`. Embed `CommandBase` for
optional IDs and metadata. Its `WithCommandID`, `WithCorrelationID`,
`WithCausationID` and `WithMetadata` methods return updated copies.

### Command Bus

Create `NewCommandBus(opts...)` and register a `CommandHandler` or call
`RegisterFunc`. Registering the same name again replaces its handler.
`Dispatch` returns `(CommandResult, error)`. Check the error and then
`result.IsSuccess()` and `result.Error`. For example, an aggregate load
failure can be carried only by the result. `DispatchAll` runs commands in
sequence and records their individual outcomes. It does not open a shared
transaction. Close the bus outside its handlers.

### Generic Handler

`NewGenericHandler[C]` wraps a function taking `context.Context` and the
concrete command `C`. Keep `CommandType` safe on the zero value of `C`.
The generic constructor uses it to discover the registration name.

### Aggregate Handler

Pass `AggregateHandlerConfig[C, A]` to `NewAggregateHandler`. Set `Store`,
`Factory` and `Executor`, plus `NewIDFunc` for commands with an empty
aggregate ID. The handler uses a concrete `*mink.EventStore`. To route saves
through `EventStoreWithOutbox`, write a handler that calls the wrapper
explicitly. See [handler examples](/docs/advanced/advanced-patterns#command-bus--cqrs).

### Built-in Middleware

`WithMiddleware` is a command bus option. Install `ValidationMiddleware` to
invoke validation and `RecoveryMiddleware` to catch panics in downstream
handlers. Timeout and retry policies are opt-in. The first wrapper registered
is the outermost. An earlier wrapper can short-circuit all later ones.
See [middleware examples](/docs/advanced/advanced-patterns#command-middleware-pipeline).

### Idempotency Store

The middleware accepts `adapters.IdempotencyStore` through
`DefaultIdempotencyConfig(store)`. Its `StoreIfAbsent` must atomically
claim a missing or expired key. The optional
`adapters.IdempotencyReservationStore` checks ownership and expiry when
saving or releasing a reservation. The handler's effects can still repeat
if a reservation expires. Read the
[key migration guidance](/docs/advanced/advanced-patterns#principal-scoped-keys)
before changing middleware versions on a shared store.

### Audit Logging

`AuditMiddleware(DefaultAuditConfig(store))` records an outcome after
downstream handling. It needs an `AuditStore`, independent of the event
adapter. Configure `WithActor` from authenticated context. A failure to
persist an audit entry can be reported to the caller but cannot roll back
a committed handler. [Audit logging](/docs/advanced/audit-logging) describes
placement, queries and retention.

### Events

| Entry point | Result | Processing |
| --- | --- | --- |
| `LoadRaw` | `[]StoredEvent` | Serialized bytes and storage metadata |
| `DecryptStoredEvent` | `StoredEvent` | Field decryption with the configured error policy |
| `ProcessStoredEvent` | `Event` | Decryption, version transformation and deserialization |
| `Load`, `LoadFrom` | `[]Event` | Typed reads via the configured serializer |
| `LoadEventsFromPosition` | `[]StoredEvent` | Raw feed for consumers that own processing |

A stream version identifies an event in one stream. A global position
identifies its location in the cross-stream feed. Keep these coordinates
separate. An unregistered type can deserialize as generic JSON. Register
all replay types before loading aggregates and use `WithStrictReplay()`
to surface missing registrations.

### Projections

Wire `NewProjectionEngine(store, opts...)` separately. Registration methods
return errors. `Start(ctx)` starts background workers and `Stop(ctx)` waits
for them subject to its context.

| Contract | How it receives work | Durability |
| --- | --- | --- |
| `InlineProjection.Apply` | Application calls `ProcessInlineProjections(ctx, events)` | Synchronous. A failure cannot undo an earlier append. |
| `AsyncProjection.ApplyBatch` and `Apply` | Engine reads from the feed | Configure `WithCheckpointStore` for progress across restarts. Handle replay. |
| `LiveProjection.OnEvent` | Application calls `NotifyLiveProjections(ctx, events)` | Best-effort notification without durable catch-up |

Projections receive `StoredEvent`. Read the
[projection decisions](/docs/adr/projection-types) before choosing a consistency model.

### Subscriptions

Use `SubscribeAll` and `SubscribeCategory` with a global cursor or
`SubscribeStream` with a stream version. Handle setup errors, close the
subscription and check `Err()` after the events channel closes. Application
code owns its durable cursor and should advance it after successful processing.

```go
sub, err := store.SubscribeAll(ctx, lastProcessed)
if err != nil {
    return err
}
defer sub.Close()
for stored := range sub.Events() {
    event, err := store.ProcessStoredEvent(ctx, stored)
    if err != nil {
        return err
    }
    if err := consume(ctx, event); err != nil {
        return err
    }
}
return sub.Err()
```

### Read Model Repository

`ReadModelRepository[T]` defines CRUD, filtered reads and counting.
Use `NewQuery().Where(...).Build()` for a `Query` value. An omitted limit
means unbounded results. Select a stable order for pagination. Additional
operations such as `ConditionalUpdater.UpdateIf` are capability-specific.
A result of `false, nil` means no row was updated. Check the relevant
[read model contracts](/docs/core/read-models) before assuming portability.

### Event Versioning & Upcasting

Use `WithUpcasters(chain)` on the event store. Validate the chain on
startup and keep persisted event names stable. The optional schema
registry is independent of the upcaster chain. It cannot verify application
semantics. See [event versioning](/docs/advanced/versioning).

### Field-Level Encryption

Use `WithFieldEncryption(NewFieldEncryptionConfig(opts...))` with a JSON
serializer. The storage adapter persists the prepared payload and metadata.
Providers implement `encryption.Provider`. Key identity and revocation
capabilities are separate. See [provider setup](/docs/advanced/security)
and [governance operations](/docs/security).

### Middleware

Check adapter capabilities **after wrapping**. In v1.1.39 the tracing
event-store wrapper forwards only `adapters.EventStoreAdapter` methods.
The metrics wrapper also exposes subscription methods and provides
`SupportsSubscriptions()` to check the underlying adapter. Neither wrapper
forwards `OutboxAppender` or `RequiresJSONData`. This can select the
non-atomic outbox fallback or defer a serializer mismatch to the driver.
Use command middleware or component-specific metrics for applications
depending on those capabilities.

A `Middleware` wraps a `MiddlewareFunc`. Forward the context supplied by
the caller and preserve both result and error.

```go
func requireTenant(next mink.MiddlewareFunc) mink.MiddlewareFunc {
    return func(ctx context.Context, cmd mink.Command) (mink.CommandResult, error) {
        if mink.TenantIDFromContext(ctx) == "" {
            err := errors.New("missing tenant")
            return mink.NewErrorResult(err), err
        }
        return next(ctx, cmd)
    }
}
```

For this common case the built-in `TenantMiddleware(nil, true)` already
requires a tenant. The example illustrates wrapping and error propagation.

### Multi-tenancy

Authenticate the principal and set `WithTenantID(ctx, id)` before dispatch.
Pass tenant metadata explicitly on append. Separate streams, restrict
read-model queries and check resource ownership in application code.
[ADR-010](/docs/adr/multi-tenancy) describes the isolation choices.

### Errors

Use `errors.Is` for categories and `errors.As` for details. A concurrency
conflict requires reloading current state and re-evaluating the command.
Blindly appending buffered events with a new expected version can violate
domain rules. See [error handling](/docs/adr/error-handling).

### Testing Utilities

Use `testing/bdd` for aggregate behavior, `testing/assertions` for event
comparisons, and `testing/projections` and `testing/sagas` for direct
fixtures. Verify adapter guarantees and restart behavior against real
storage. [Testing](/docs/guide/testing) describes the infrastructure.

---

Next: [Advanced Patterns →](/docs/advanced/advanced-patterns)
