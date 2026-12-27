---
title: Architecture
sidebar_position: 3
---

# Architecture

The root package is `mink`, imported as `go-mink.dev`. Applications supply
aggregates, handlers, stores and projections. Dependencies point from the
application into a set of small contracts. A concrete adapter can depend on
these contracts without making the core depend on its database driver.

## High-level overview

```mermaid
flowchart TB
    App[Application] --> Bus[Command bus and handlers]
    Bus --> Store[Event store]
    App --> Engine[Projection engine]
    Engine -->|catch up| Store
    Engine --> Models[Read model repository]
    Store -->|serialized records| Log[EventStoreAdapter]
    Store -->|optional| Crypto[Encryption provider]
    PG[PostgreSQL] -. implements .-> Log
    Mem[Memory] -. implements .-> Log
    PG -. implements .-> Models
    Local[InMemoryRepository] -. implements .-> Models
```

The arrows show callers and implementations. Appending a record does not
implicitly notify the projection engine, dispatch a saga or publish a message.

## Core components

| When you need to… | Start here | Responsibility |
|---|---|---|
| Decide whether an action is allowed | Your command handler and aggregate | Authorization, invariants, business events and their application to state |
| Dispatch work | `bus.go`, `handler.go`, `middleware.go`, `idempotency.go` | Dispatch, middleware order and optional reservation of request keys |
| Save or replay events | `aggregate.go`, `store.go`, `serializer.go` | Expected version, serialization and the read pipeline |
| Select a storage backend | `adapters/adapter.go` and the focused files in `adapters/` | Shared events, errors and capability interfaces |
| Populate a view | `projection.go`, `projection_engine.go`, `rebuilder.go` | Explicit inline/live delivery and asynchronous catch-up |
| Query or change a view | `repository*.go`, `predicate.go`, `claim.go`, `backfill.go` | Public repository types, optional mutations and memory behavior |
| Coordinate work | `saga_manager.go`, `outbox.go`, `outbox_processor.go` | Saga transitions, route selection and delivery attempts |
| Evolve or inspect data | `versioning.go`, `schema_registry.go`, `replay_safety.go` | Event schema compatibility, upcasting and type discovery |
| Apply a governance policy | `subject*.go`, `inventory.go`, `eraser.go`, `retention.go`, `verify.go` | Discovery, scoped actions and verification. Applications provide policy, identity and evidence. |

## Data flow

### Write path (commands)

1. The application configures a command bus and registers handlers. A handler can load an aggregate and apply domain events. The bus alone performs no persistence.
2. `EventStore.SaveAggregate` prepares pending events and uses an expected stream version. `Append` also supports direct writes. The standard path serializes, attaches configured version metadata and applies configured field encryption.
3. The adapter checks concurrency and persists the batch. It owns backend errors, constraints, ordering and rollback. A successful write means the events were stored. Other effects have their own completion boundaries.
4. For a routed outbox write, `EventStoreWithOutbox` uses `adapters.OutboxAppender` when available. Otherwise the event append and message scheduling are separate operations. The publisher runs later and can be called more than once.

### Read path (queries)

`Load` retrieves stream records after an exclusive version. A consumer of raw
adapter records can use `ProcessStoredEvent` to apply the store's configured
read processing, including decryption and upcasting before deserialization.
Register historical event types before replaying a cold store.

Applications choose between synchronous `ProcessInlineProjections`,
asynchronous catch-up from positions and `NotifyLiveProjections`. Calling
the inline method after an append cannot roll the append back. Keep handlers
idempotent and distinguish a stored checkpoint from progress held in memory.
Read the [known cursor and replay limitations](/docs/advanced/architecture-review)
before depending on unattended catch-up or in-place rewrites.

## Adapter architecture

The mandatory interface is `adapters.EventStoreAdapter`. A read model, a saga
store and a publisher are separate dependencies. A PostgreSQL read-model
transaction created through `WithTx` does not enlist the event store. A
`*sql.Tx` must stay on the transaction-bound path until its owner commits or
rolls back. See [Go transaction guidance](https://go.dev/doc/database/execute-transactions).

The memory event log lives in `adapters/memory`. Its companion checkpoint,
audit, idempotency, saga and outbox stores are separate values. The in-memory
read-model implementation lives in the root package. PostgreSQL uses
`database/sql` with pgx's standard-library driver by default, plus native
PostgreSQL query and administration helpers in `adapters/postgres`. It polls
for events. Storage, server operations and CLI commands have separate support
requirements.

See the [capability matrix](/docs/core/adapters), [new adapter checklist](/docs/guide/implementing-an-adapter)
and [architecture review](/docs/advanced/architecture-review).

## Package structure

| Location | Ownership and dependencies |
|---|---|
| `go-mink.dev` | Public API and orchestration. Imports shared adapters, encryption contracts and internal mapping helpers. |
| `adapters/` | Common records, error classification, inventory, audit, schema inspection and migration contracts. Some optional interfaces are SQL-specific. |
| `adapters/memory` | Process-local event store and companion stores for tests. No durability across restarts. |
| `adapters/postgres` | SQL and driver behavior, schema, projections' repositories, feeds, jobs, diagnostics, administration, claims and migrations. |
| `internal/readmodel` | Shared field/column naming logic private to this module. |
| `encryption/`, `serializer/` | Provider contracts and implementations under `encryption`. The serializer contract is in the root, with extra implementations under `serializer/msgpack` and `serializer/protobuf`. |
| `middleware/`, `outbox/` | Prometheus and tracing integrations, plus Kafka, SNS and webhook transports. The processors remain in the root. |
| `cmd/mink`, `cli/` | Executable, command assembly, adapter selection, configuration and presentation. |
| `testing/`, `examples/` | Reusable tests and runnable programs. Infrastructure helpers belong here or in backend-specific tests. |

When adding code, start from the caller that needs the behavior. Put
single-engine syntax and coordination near the driver. If multiple callers
need the same observable guarantee, specify the behavior in a small interface
and reuse a black-box test. Keep compatibility exports in place during any
later extraction. The [Go module layout guide](https://go.dev/doc/modules/layout)
explains when a helper can remain private.

## Thread safety

Treat an aggregate instance and mutable query builder as caller-owned.
Configure registries and middleware before starting workers. A concurrency-safe
store cannot protect a shared aggregate from concurrent edits. A database
version check coordinates separate writers. A process-local mutex does not
coordinate replicas. Stop consumers before closing stores and follow the
constructor's ownership rules for injected resources.
