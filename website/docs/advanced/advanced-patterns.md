---
title: Advanced Patterns
sidebar_position: 8
---

# Advanced Patterns

---

## Command Bus & CQRS

The bus routes a command to one handler by the string returned from
`CommandType()`. Registering a second handler for the same name replaces the
first. Keep that method independent of instance fields because generic handlers
call it on the zero value of their command type.

### Command Definition

`mink.Command` requires `CommandType() string` and `Validate() error`.
Install `mink.ValidationMiddleware()` to run validation during dispatch.
`CommandBase` supplies optional correlation, causation, command ID and metadata fields.

```go
type CreateOrder struct {
    mink.CommandBase
    CustomerID string `json:"customerId"`
    Items      []Item `json:"items"`
    RequestID  string `json:"requestId,omitempty"`
}

func (CreateOrder) CommandType() string { return "CreateOrder" }
func (CreateOrder) AggregateID() string { return "" } // Request a new ID.
func (c CreateOrder) Validate() error {
    if c.CustomerID == "" {
        return mink.NewValidationError("CreateOrder", "CustomerID", "required")
    }
    return nil
}
```

### Command Handler (Type-Safe Generics)

```go
// GenericHandler provides type-safe command handling
handler := mink.NewGenericHandler[CreateOrder](func(ctx context.Context, cmd CreateOrder) (mink.CommandResult, error) {
    // Create aggregate and apply command
    order := NewOrder(uuid.NewString())
    if err := order.Create(cmd.CustomerID, cmd.Items); err != nil {
        return mink.CommandResult{}, err
    }

    // Persist using event store
    if err := store.SaveAggregate(ctx, order); err != nil {
        return mink.CommandResult{}, err
    }

    return mink.NewSuccessResult(order.AggregateID(), order.Version()), nil
})

```

### AggregateHandler (Combined Load/Save)

As an alternative, supply an `AggregateHandlerConfig`. An empty
`AggregateID()` requests a new ID via `NewIDFunc`. A nonempty ID loads the
existing aggregate before calling `Executor`. A successful executor leads to
`SaveAggregate`. Both examples assume the application's `NewOrder` and `Item` types.

```go
handler := mink.NewAggregateHandler(mink.AggregateHandlerConfig[CreateOrder, *Order]{
    Store: store,
    Factory: NewOrder,
    NewIDFunc: uuid.NewString,
    Executor: func(ctx context.Context, agg *Order, cmd CreateOrder) error {
        return agg.Create(cmd.CustomerID, cmd.Items)
    },
})
```

### Command Bus

Check both return values. An aggregate handler can report a failed result
with a nil Go error. A duplicate in progress also follows that path.

```go
bus := mink.NewCommandBus(mink.WithMiddleware(mink.ValidationMiddleware()))
bus.Register(handler)
result, err := bus.Dispatch(ctx, CreateOrder{
    CustomerID: "cust-123",
    Items:      []Item{{SKU: "WIDGET-01", Qty: 2}},
})
if err != nil {
    return err
}
if !result.IsSuccess() {
    if result.Error != nil {
        return result.Error
    }
    return errors.New("order command failed")
}
```

### Command Middleware Pipeline

Install middleware at setup time. The first wrapper runs outermost. Reject
unauthenticated requests in the application and set a verified tenant on
the context with `mink.WithTenantID` before dispatch. The tenant middleware
below rejects a missing tenant. An extractor that reads from the command
should only be used with trusted input.

```go
bus := mink.NewCommandBus()
bus.Use(
    mink.RecoveryMiddleware(),
    mink.TenantMiddleware(nil, true),
    mink.ValidationMiddleware(),
    mink.CorrelationIDMiddleware(nil),
    mink.CausationIDMiddleware(),
    mink.NewLoggingMiddleware(logger).Middleware(),
    mink.MetricsMiddleware(metrics),
    mink.TimeoutMiddleware(5*time.Second),
)
```

Only install `mink.RetryMiddleware(config)` around operations that are
safe to repeat. Use `RetryConfig.ShouldRetry` to classify failures. A timeout
signals cancellation through the context. The handler must observe it.

### Built-in Middleware Reference

| Middleware | Description |
|-----------|-------------|
| `ValidationMiddleware()` | Calls `cmd.Validate()` before handling |
| `RecoveryMiddleware()` / `RecoveryMiddlewareWithOptions(opts...)` | Catches panics and returns `PanicError`; `Value` holds only a `PanicValueSummary` (the panic value's type, plus its message for a Go runtime error) and `CommandData` holds only the command type and aggregate id — `RecoveryMiddlewareWithOptions(mink.WithPanicValueCapture())` / `(mink.WithPanicCommandCapture())` opt into the raw value / full command JSON |
| `NewLoggingMiddleware(logger).Middleware()` | Logs command start/end with timing |
| `MetricsMiddleware(metrics)` | Records command count, duration, errors |
| `TimeoutMiddleware(duration)` | Adds context timeout |
| `RetryMiddleware(config)` | Retries failures using the configured attempt limit, backoff and optional predicate |
| `CorrelationIDMiddleware(generator)` | Sets/generates correlation ID (a random v4 UUID when `generator` is nil) |
| `CausationIDMiddleware()` | Tracks event causation chain |
| `TenantMiddleware(extractor, required)` | Uses the tenant already on the context (set server-side by your auth layer via `WithTenantID`); otherwise reads it from the command via `extractor`; fails validation when `required` and none is found |
| `IdempotencyMiddleware(config)` | Reserves keys and replays stored results within the configured scope and lifetime |

:::note Security note
`RecoveryMiddleware()` keeps its `func() Middleware` signature; the options below are taken
by `mink.RecoveryMiddlewareWithOptions(opts ...RecoveryOption)`, which with no options is
the same middleware. By default a
recovered panic's `PanicError.Value` is `mink.PanicValueSummary(r)` — a string naming the
panic value's type (`redacted panic value of type *orders.PlaceOrder`) and, only for a Go
runtime error such as a nil dereference, its message — and `PanicError.CommandData` is a
small JSON summary (`{"commandType": ..., "aggregateId": ...}`), never the command's own
fields. Handlers routinely panic with the command, the aggregate, an event or a message
formatted from one of them, and commands routinely carry PII and secrets, so both would
otherwise be copied into error values, logs and crash reports; `PanicError.Error()` prints at
most the summary regardless. Pass `mink.WithPanicValueCapture()` (raw panic value in
`Value`) and/or `mink.WithPanicCommandCapture()` (full command JSON in `CommandData`) to
`mink.RecoveryMiddlewareWithOptions` only when everything that consumes `PanicError` is
trusted with those contents. `PanicValueSummary` itself never panics: a typed nil pointer
panic value such as `panic((*runtime.TypeAssertionError)(nil))` renders as
`redacted panic value of type *runtime.TypeAssertionError (nil)` without its `Error()`
being called, so the middleware returns a `PanicError` instead of unwinding a second time.
:::

---

## Idempotency

The middleware reserves a key before dispatch and caches selected outcomes.
The reservation and the handler's side effects are separate operations.

### Idempotency Store Interface

`mink.IdempotencyStore` aliases [`adapters.IdempotencyStore`](https://pkg.go.dev/go-mink.dev/adapters#IdempotencyStore).
Implement `Exists`, `Get`, `Store`, `StoreIfAbsent`, `Delete` and `Cleanup`.
A missing `Get` returns `nil, nil`. Implement the optional
`IdempotencyReservationStore` for ownership checks at finalization.

### In-Memory Store (Testing)

```go
import "go-mink.dev/adapters/memory"

store := memory.NewIdempotencyStore()
defer store.Close()

// Use with middleware
bus.Use(mink.IdempotencyMiddleware(mink.DefaultIdempotencyConfig(store)))
```

### PostgreSQL Store (Production)

```go
import "go-mink.dev/adapters/postgres"

// db is an application-owned *sql.DB.
store := postgres.NewIdempotencyStore(db)

// Initialize schema (run once)
if err := store.Initialize(ctx); err != nil {
    log.Fatal(err)
}

// Use with middleware
bus.Use(mink.IdempotencyMiddleware(mink.DefaultIdempotencyConfig(store)))
```

### Idempotency Key Generation

```go
// RequestID must come from a trusted source. Namespace explicit keys by
// operation because the middleware uses them verbatim within a scope.
func (c CreateOrder) IdempotencyKey() string {
    if c.RequestID != "" {
        return c.CommandType() + ":" + c.RequestID
    }
    return "" // Fall back to the content hash.
}

// Auto-generated keys use SHA256 hash of command content
// Format: "CreateOrder:<hash>". A command that cannot be JSON-serialized yields ""
// — "no idempotency guarantee": the middleware passes it straight through to the
// handler and stores nothing, rather than deduplicating it against a shared key.
// (An IdempotencyKey() that returns "" likewise falls back to the content hash.)
```

### Idempotency Configuration

```go
cfg := mink.DefaultIdempotencyConfig(store)
cfg.TTL = time.Hour
cfg.ReservationTTL = 5 * time.Minute
bus.Use(mink.IdempotencyMiddleware(cfg))
```

#### Fail-closed on store outage

The default is **fail-open**. A failed initial lookup or reservation lets
the handler run without deduplication. Use `FailClosed` to reject these
errors before dispatch. A missing key still passes through. If finalization
fails after dispatch, the middleware returns the handler outcome. Retrying
can repeat a committed effect, even with `FailClosed`.

```go
config := mink.IdempotencyConfig{
    Store:      store,
    TTL:        1 * time.Hour,
    FailClosed: true, // Reject failed lookups and reservations.
}
bus.Use(mink.IdempotencyMiddleware(config))
```

#### Principal-scoped keys

Keys are scoped per principal before they reach the store: `Scope` (default
`mink.DefaultIdempotencyScope`, which returns the tenant set by `TenantMiddleware` /
`mink.WithTenantID`) is prepended in a length-prefixed encoding, `<len(scope)>:<scope>|<key>`
(`8:tenant-a|req-1`), so two tenants presenting the same client request id can never replay
or suppress each other's commands. Spelling out the scope's byte length makes the encoding
injective: no client-chosen key, even one containing `|` or `:`, can make one scope's key
collide with another's (tenant `a` + key `b|x` → `1:a|b|x`; tenant `a|b` + key `x` →
`3:a|b|x`). Run the tenant middleware *before* the idempotency middleware. A `Scope`
returning `""` disables tenant scoping. Ordinary unscoped keys stay unchanged.
An unscoped key starting with a decimal number followed by `:` gets a `0:|` prefix,
including when it already starts with `0:|`. This keeps unscoped requests separate
from tenant keys.

Keys containing the reserved `:sha256:` marker and keys longer than
`mink.MaxIdempotencyKeyLength` (255 bytes after scoping) use a digest of the full
encoded key. The scope and command name stay visible up to the space available.
`NewIdempotencyRecord` likewise bounds
`CommandType` and `AggregateID` to `mink.MaxIdempotencyFieldLength` (255 bytes).
`mink.EffectiveIdempotencyKey(cmdType, scope, key)` computes the exact key the middleware
will store, for inspection or pre-seeding.

**Before upgrading**, drain outstanding requests and expire or migrate all
affected records. A retry can execute the command again when an existing
record is only reachable by its old key. Include all of the following.

- Every unscoped key starting with one or more ASCII decimal digits followed
  by `:`, including `123:order` and `0:|x`, even when it could never have been
  a valid tenant encoding.
- Scoped and unscoped keys containing `:sha256:` anywhere in the original key.
- Shortened unscoped keys whose command names start with digits followed by `:`.

Use trusted ownership data and the original inputs to
`mink.EffectiveIdempotencyKey` for migration. If you cannot recover those
inputs, wait for the records to expire. Avoid mixing middleware versions
on the same store.

:::warning Idempotency keys must come from trusted input
Derive idempotency keys from **authenticated / server-controlled** fields. If
an attacker can influence the key — for example via
`mink.IdempotencyKeyFromField` over a user-supplied field — they can collide
with a victim's key and **suppress or replay** that victim's command. The
default `mink.GetIdempotencyKey` (which hashes the full serialized command with
SHA-256 when the command supplies no key of its own) is safe, and the default
`Scope` already prefixes the tenant; when commands are per-user *within* a tenant,
scope a client-supplied request ID to the authenticated user as well (e.g. a
`Scope` that returns `tenant + ":" + user`).
:::

### Idempotency Flow

```
1. Command arrives
2. IdempotencyMiddleware generates key
3. Check if key exists in store
   ├─ EXISTS: Return cached result (skip handler)
   └─ MISSING OR EXPIRED: Reserve atomically, or stop if another worker won
4. Handler processes command
5. Store the result or release the reservation if still owned
6. Return result to caller
```

A replay returns the stored aggregate ID and version on success. It does
not reconstruct `CommandResult.Data`. `StoreErrors` covers both a returned Go error and an error embedded in the
result, including cancellation. A returned error wins over a contradictory
success. Stored failures replay as a failed result carrying an
`IdempotencyReplayError`. Leave this option off to retry failures. Finalization and any follow-up cleanup each have a five-second timeout
independent of caller cancellation.

Defaults are 24 hours for completed records and five minutes for in-flight
reservations. Use `SkipCommands` to exclude selected command types.

The memory and PostgreSQL stores implement `mink.IdempotencyReservationStore`.
Each reservation has a fresh token in the response column. A late handler cannot
replace a newer result or release another handler's reservation. A failed
reservation in fail-open mode runs the handler without recording the result.
Set `ReservationTTL` longer than the slowest handler. Once it expires another
worker can start, and the token only protects the idempotency record. External
effects still need their own deduplication.

Custom stores must replace expired keys atomically in `StoreIfAbsent` and preserve
the token. Implement `FinalizeReservation` to check the token and expiry in the
same operation as the update or delete. For stores without this capability, a
best-effort read before the write leaves a race with concurrent replacement.

### PostgreSQL Schema

```sql
-- Inspect the installed schema through the PostgreSQL CLI.
-- Use the configured schema and table name if customized.
\d mink_idempotency
```

The PostgreSQL store's `Initialize(ctx)` installs the key, result, timestamps,
expiry and response column used by the ownership protocol. Use its generated
DDL for your installed version when provisioning the database.

---

## Correlation & Causation Tracking

Track request flow through distributed systems.

### Correlation ID

Links all events/commands from a single external request.

```go
bus.Use(mink.CorrelationIDMiddleware(nil))
// Inside a handler:
id := mink.CorrelationIDFromContext(ctx)
```

### Causation ID

Links events to the command/event that caused them.

```go
bus.Use(mink.CausationIDMiddleware())
// Inside a handler:
id := mink.CausationIDFromContext(ctx)
```

The middleware uses the context value first, then a command's causation ID
or command ID when present.

### Metadata Propagation

`CommandBase` helpers return updated copies. The bus does not stamp these
values on stored events. Add only the fields you intend to persist.

```go
cmd := CreateOrder{
    CommandBase: mink.CommandBase{}.WithCorrelationID("external-request-id").
        WithMetadata("source", "web-api"),
    CustomerID: "cust-123",
}
result, err := bus.Dispatch(ctx, cmd)
```

In a handler using `Append`, propagate verified context values explicitly.

```go
md := mink.Metadata{}.
    WithCorrelationID(mink.CorrelationIDFromContext(ctx)).
    WithCausationID(mink.CausationIDFromContext(ctx)).
    WithTenantID(mink.TenantIDFromContext(ctx))
return store.Append(ctx, streamID, events, mink.ExpectVersion(version), mink.WithAppendMetadata(md))
```

---

## Saga / Process Manager

Use a saga for a process spanning several aggregates or services. A
compensating command is a separate action that can fail. The application
decides what to undo and how to identify each operation across retries.

### Core Interfaces

- [`mink.Saga`](https://pkg.go.dev/go-mink.dev#Saga) supplies event routing,
  transitions, compensation, state serialization and lifecycle accessors.
- [`adapters.SagaStore`](https://pkg.go.dev/go-mink.dev/adapters#SagaStore)
  persists state, processed event IDs and the optimistic concurrency version.
  Successful saves update the version. A process-local lock cannot serialize
  workers in different processes.
- `adapters.SagaCorrelationTypeFinder` scopes correlation lookups by saga
  type. Both bundled stores implement it.

### SagaBase - Default Implementation

Embed `mink.SagaBase` and initialize it with `mink.NewSagaBase(id, sagaType)`.
Implement `HandledEvents`, `HandleEvent`, `Compensate`, `IsComplete`, `Data`
and `SetData`. Include every value needed after restart in `Data()`, and
test restoration from JSON in addition to in-memory state.

### Example: Order Fulfillment Saga

A saga receives `mink.StoredEvent` with serialized data. This excerpt assumes
JSON and a single schema version. For versioned events, use the configured
store's `ProcessStoredEvent` to obtain a typed event. The manager already
decrypts handled events before calling the saga.

```go
func (s *OrderFulfillmentSaga) HandleEvent(ctx context.Context, event mink.StoredEvent) ([]mink.Command, error) {
    switch event.Type {
    case "OrderCreated":
        var created OrderCreated
        if err := json.Unmarshal(event.Data, &created); err != nil {
            return nil, err
        }
        s.OrderID = created.OrderID
        return []mink.Command{RequestPayment{OrderID: created.OrderID}}, nil
    case "PaymentReceived":
        s.PaymentReceived = true
        return []mink.Command{ReserveInventory{OrderID: s.OrderID}}, nil
    }
    return nil, nil
}
```

Use a stable operation ID for each command. A command can succeed before
the manager saves the saga's processed-event record. Conflicts, a crash or
a replay can repeat that command.

### Saga Manager

`Start` blocks until cancellation, subscription closure or an operational error.
Supply `WithSagaStore` and `WithCommandBus`. The store's event adapter must
implement `adapters.SubscriptionAdapter` for this path. Use `StartAsync` when
the application needs to manage the loop from another goroutine.
`Stop()` waits for the loop to exit.

`Position()` is the last successfully handled global position. Persist it
outside the manager and pass it to `SetPosition` before restarting. An
unresolved delivery error stops the loop before advancing the cursor.
After correcting the error, call `Start` again. Manual `ProcessEvent` tries
all matching saga types and returns unresolved errors without moving the
cursor. A persisted compensation outcome counts as handled.

:::warning Upgrading saved cursors
Through v1.1.39 the loop stored the **next** position. Subtract one from
a nonzero cursor known to use that convention. Leave zero unchanged.
Older loops could advance past errors. Reconcile failures and replay from
an earlier verified checkpoint when the saved progress is uncertain.
:::

### Usage Example

```go
manager := mink.NewSagaManager(store,
    mink.WithSagaStore(sagaStore),
    mink.WithCommandBus(commandBus),
    mink.WithSagaRetryAttempts(3),
    mink.WithSagaTimeout(5*time.Minute),
)

manager.Register("OrderFulfillment",
    func(id string) mink.Saga { return NewOrderFulfillmentSaga(id) },
    mink.SagaCorrelation{
        SagaType: "OrderFulfillment",
        StartingEvents: []string{"OrderCreated"},
        CorrelationIDFunc: func(e mink.StoredEvent) string {
            // All participating streams must carry the same workflow ID.
            return e.Metadata.CorrelationID
        },
    },
)
return manager.Start(ctx)
```

:::note Security note
- **Correlation ids are type-scoped.** A correlation id that already belongs to a saga of a
  *different* type is never hydrated into — or overwritten by — this saga: with a store that
  implements `FindByCorrelationIDAndType` both types coexist, otherwise processing fails
  with `mink.ErrSagaTypeMismatch`.
- **Retry capture never persists decrypted PII.** With `WithSagaRetryCapture()`, a
  field-encrypted trigger event is captured as a *locator* (stream id, version, global
  position, type, id, timestamp) rather than as its decrypted payload. `RetrySaga` /
  `ResumeStalled` reload it through the normal decrypt path — so the manager must have been
  built with an `EventStore`, and a re-drive fails with the decryption error once the
  subject's key has been revoked. A locator is marked explicitly
  (`Metadata.Custom["$saga_trigger_locator"] = "true"`), never inferred from an empty
  payload, so a plaintext trigger with no `Data` is captured whole like any other plaintext
  event; the reload reads exactly one event by version (`StreamQueryAdapter.GetStreamEvents`
  with limit 1 on the shipped adapters) and refuses to re-drive if the stored event's id,
  type, version or global position disagree with the locator.
  Decrypted deliveries carry the reserved `$mink_decrypted` metadata marker.
  Pass the complete event to `ProcessEvent`, `StartSaga` or `StartSagaAsync`
  so retry capture can recognize protected data. The store removes the
  delivery marker on append.
- **Registered name = `SagaType()`.** `Register(name, factory, ...)` logs an error when the
  sagas the factory produces report a different `SagaType()`, and processing a starting
  event for such a registration fails with `ErrSagaTypeMismatch` instead of persisting a row
  that type-scoped lookups and re-drives could never find.
:::

### Timeouts & Abandoned-Saga Compensation

The optional timeout sweep selects `Running` sagas whose last update is
at or before the cutoff. It does not select already compensating sagas.
`WithSagaSweepInterval` configures the cadence. If omitted, the manager
uses its poll interval with a one-second minimum. A zero timeout disables
the sweep. The manager reloads each candidate, checks its status and age
again, and saves `Compensating` with the current version before dispatch.
Only the winner of that optimistic write compensates. After a crash,
reconcile interrupted compensation before retrying external effects.

```go
manager := mink.NewSagaManager(store,
    mink.WithSagaStore(sagaStore),
    mink.WithCommandBus(commandBus),
    mink.WithSagaTimeout(5*time.Minute),
    mink.WithSagaSweepInterval(30*time.Second),
)
```

### Saga Store

```go
// PostgreSQL implementation
sagaStore := postgres.NewSagaStore(db,
    postgres.WithSagaSchema("myapp"),
    postgres.WithSagaTable("sagas"),
)

// Initialize schema
if err := sagaStore.Initialize(ctx); err != nil {
    log.Fatal(err)
}

// In-memory for testing
testStore := memory.NewSagaStore()
```

### PostgreSQL Schema

```sql
-- In psql, inspect the table initialized by the preceding example.
\d myapp.sagas
```

Use the saga store's `Initialize` method to install the configured schema,
including indexes and columns for processed events and version checks.

### Testing Sagas

Use `testing/sagas.NewMinkSagaAdapter` with `TestSaga` for direct
`GivenEvents` and `ThenCommands` checks. Use `TestCompensation` for
a failed step. Exercise manager restarts and duplicate commands separately
with a real saga store. A direct fixture bypasses subscription delivery,
optimistic concurrency and persistence.

---

## Audit Logging

Record command outcomes with audit middleware. Its position determines
which attempts reach the store.

```go
auditStore := memory.NewAuditStore() // or postgres.NewAuditStoreFromAdapter(adapter)
bus.Use(mink.AuditMiddleware(mink.DefaultAuditConfig(auditStore)))

// Query the trail (filters AND together; a zero-value query returns all):
failed := false
entries, _ := auditStore.Find(ctx, mink.AuditQuery{Actor: "user-42", Success: &failed})
```

An `AuditEntry` captures the command type, actor, tenant,
correlation/causation, aggregate, duration and outcome. The default
fail-open policy logs write failures. Set `FailClosed` to surface them to
the caller. An audit failure cannot roll back handler effects. See the
[Audit Logging guide](/docs/advanced/audit-logging) for the actor model, querying,
retention, and the PostgreSQL schema.

---

## Outbox Pattern

Append events and schedule messages in one operation when the adapter supports
`OutboxAppender`. Publishing happens later, outside that transaction. Give
consumers a durable way to deduplicate deliveries.

### Core Types

```go
// OutboxMessage represents a message to be published
type OutboxMessage struct {
    ID            string
    AggregateID   string
    EventType     string
    Destination   string            // "webhook:https://example.com", "kafka:orders", "sns:arn:..."
    Payload       []byte
    Headers       map[string]string
    Status        OutboxStatus
    Attempts      int
    MaxAttempts   int
    LastError     string
    ScheduledAt   time.Time
    LastAttemptAt *time.Time
    ProcessedAt   *time.Time
    CreatedAt     time.Time
}

type OutboxStatus int
const (
    OutboxPending    OutboxStatus = iota // Waiting to be processed
    OutboxProcessing                     // Currently being delivered
    OutboxCompleted                      // Successfully delivered
    OutboxFailed                         // Delivery failed
    OutboxDeadLetter                     // Exceeded max retries
)
```

### OutboxStore Interface

```go
// OutboxStore defines the interface for outbox message persistence
type OutboxStore interface {
    Schedule(ctx context.Context, messages []*OutboxMessage) error
    ScheduleInTx(ctx context.Context, tx interface{}, messages []*OutboxMessage) error
    FetchPending(ctx context.Context, limit int) ([]*OutboxMessage, error)
    MarkCompleted(ctx context.Context, ids []string) error
    MarkFailed(ctx context.Context, id string, lastErr error) error
    RetryFailed(ctx context.Context, maxAttempts int) (int64, error)
    ReclaimStale(ctx context.Context, olderThan time.Duration) (int64, error)
    MoveToDeadLetter(ctx context.Context, maxAttempts int) (int64, error)
    GetDeadLetterMessages(ctx context.Context, limit int) ([]*OutboxMessage, error)
    Cleanup(ctx context.Context, olderThan time.Duration) (int64, error)
    Initialize(ctx context.Context) error
    Close() error
}
```

### EventStoreWithOutbox

`EventStoreWithOutbox` shares the ordinary event store's validation,
registration, serialization, encryption, subject indexing and aggregate
bookkeeping. Both bundled adapters support `adapters.OutboxAppender`. For
PostgreSQL, create the outbox from the same adapter and call its `Initialize`
before use. Check `adapters.Resolve[adapters.OutboxAppender](store.Adapter())`
when configuring an instrumented store that requires atomic scheduling.

On a legacy adapter without this capability, a scheduling error can follow
a committed append. In this case the aggregate version and original version
advance and its pending changes are cleared. Reconcile missing deliveries
from the stored events. Retrying the aggregate save will not recreate them.

```go
import (
    "go-mink.dev"
    "go-mink.dev/adapters/memory"
)

// Create stores
adapter := memory.NewAdapter()
store := mink.New(adapter)
outboxStore := memory.NewOutboxStore()

// Define routes: which events go where
routes := []mink.OutboxRoute{
    {
        EventTypes:  []string{"OrderCreated", "OrderShipped"},
        Destination: "kafka:orders",
    },
    {
        EventTypes:  []string{"OrderShipped"},
        Destination: "webhook:https://partner.example.com/events",
    },
    {
        Destination: "sns:arn:aws:sns:us-east-1:123456:all-events", // All events
    },
}

// Create event store with outbox
esWithOutbox := mink.NewEventStoreWithOutbox(store, outboxStore, routes,
    mink.WithOutboxMaxAttempts(10),
)

// Choose Append or SaveAggregate for a given event.
if err := esWithOutbox.Append(ctx, "Order-123", []interface{}{
    OrderCreated{OrderID: "123", CustomerID: "cust-456"},
}); err != nil {
    return err
}
```

### OutboxRoute Configuration

Routes run before the database assigns an event ID, stream version or global
position. The first argument to both callbacks is always nil. Read the
prepared bytes, stream ID, type and metadata from the second argument.
The filter runs first. Returning false skips the route. Each callback receives
its own copy, so changing the input cannot alter a stored event or another
route. If a transform returns an error, the entire append fails before any
event or message is written. Older versions could silently omit that message.
Keep callbacks deterministic and free of external effects.

```go
// Routes define which events get published where
type OutboxRoute struct {
    EventTypes  []string                           // Empty = all events
    Destination string                             // "prefix:target"
    Transform   func(event interface{}, stored StoredEvent) ([]byte, error)  // Optional payload transform
    Filter      func(event interface{}, stored StoredEvent) bool             // Optional filter
}
```

### Outbox Processor

The processor polls for pending messages and delivers them via registered
publishers. A crash after publication and before acknowledgment can cause
redelivery. Configure `WithProcessingTimeout` for the whole claimed batch,
including time spent waiting for earlier messages.

The bundled stores implement `mink.FencedOutboxStore`. The processor captures
each message's `Claim()` before invoking a publisher. `CompleteClaims` and
`FailClaim` compare the message ID, attempt count, recorded claim time and
processing status atomically. Once `ReclaimStale` resets a message, the old
claim returns `mink.ErrOutboxClaimLost`. Passing the timeout alone does not
revoke it. A mixed completion batch still completes every current claim.
Only failed attempts can transition to retry or dead letter.

Upgrade every worker before relying on this protection. The PostgreSQL
schema already stores the necessary fields. Legacy stores or wrappers
exposing only `mink.OutboxStore` use the ID-only `MarkCompleted` and
`MarkFailed` methods. They cannot reject a stale worker. Receiver-side
deduplication is necessary in both cases.


Log lines that name a destination treat it as sensitive. A destination whose prefix the
application registered (the `EventStoreWithOutbox` "Failed to transform outbox payload" line)
is reduced to its origin — `<prefix>:scheme://host[:port]`, with userinfo, path, query and
fragment dropped — so a webhook URL carrying a token in its path or query never reaches your
logs; non-URL destinations such as `kafka:orders` are logged as-is. A destination with **no**
registered publisher is stored data of unknown format (even its prefix may be a credential),
so the processor's "No publisher for destination" line never prints it: it carries the message
`id`, a `destination_digest` (the first 12 hex digits of the SHA-256 of the stored value —
enough to match the row, useless for recovering it) and the `destination_length`, and the
error persisted as the message's `last_error` reads
`mink: publisher not found for destination: destination digest <12 hex>`
(`errors.Is(err, mink.ErrPublisherNotFound)` still holds).

```go
import (
    "go-mink.dev"
    "go-mink.dev/outbox/webhook"
    "go-mink.dev/outbox/kafka"
)

// Create publishers
webhookPub := webhook.New(
    webhook.WithTimeout(10 * time.Second),
    webhook.WithDefaultHeaders(map[string]string{
        "Authorization": "Bearer token123",
    }),
)

kafkaPub := kafka.New(
    kafka.WithBrokers("localhost:9092"),
)

// Create and configure processor
processor := mink.NewOutboxProcessor(outboxStore,
    mink.WithPublisher(webhookPub),
    mink.WithPublisher(kafkaPub),
    mink.WithBatchSize(100),
    mink.WithPollInterval(1 * time.Second),
    mink.WithMaxRetries(5),
    mink.WithRetryBackoff(5 * time.Second),
    mink.WithCleanupInterval(1 * time.Hour),
    mink.WithCleanupAge(7 * 24 * time.Hour),
)

// Start processing
err := processor.Start(ctx)

// Graceful shutdown
stopCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
defer cancel()
processor.Stop(stopCtx)
```

### Built-in Publishers

**Webhook Publisher** - HTTP POST delivery:
```go
import "go-mink.dev/outbox/webhook"

pub := webhook.New(
    webhook.WithTimeout(10 * time.Second),
    webhook.WithDefaultHeaders(map[string]string{
        "X-API-Key": "secret",
    }),
    webhook.WithRequireHTTPS(),                                   // "http://" → ErrHTTPSRequired
    webhook.WithAllowedHosts("hooks.example.com", "*.partner.io"), // anything else → ErrHostNotAllowed (fails closed)
    webhook.WithSigningSecret(signingKey),                        // X-Outbox-Timestamp + X-Outbox-Signature
)
// Destination format: "webhook:https://example.com/events"
```

:::note Security note
The default client **never follows redirects**: a 3xx fails the delivery (retry /
dead-letter) instead of re-sending the payload and default headers — typically a bearer
token — to a host you did not configure. A client injected with `WithHTTPClient` is never
used as-is or mutated: the publisher works on a shallow copy, a client whose `CheckRedirect`
is `nil` refuses redirects exactly like the default client, and a client with its own
`CheckRedirect` (to deliberately follow redirects) has every hop validated against the
publisher's policy — `http`/`https`, non-empty host, `WithRequireHTTPS`, `WithAllowedHosts`,
read at request time — before its function runs, failing with the same `ErrHostNotAllowed` /
`ErrHTTPSRequired` / `ErrInvalidDestination` without contacting the host. Every destination
is parsed before sending (`http`/`https` with a non-empty host, else `ErrInvalidDestination`),
message headers containing CR/LF are rejected with `ErrInvalidHeader`, error strings carry
only `scheme://host[:port]` — never userinfo, path, query or fragment, so a Slack/Discord-style
path secret never reaches the persisted `last_error` — and response bodies are drained up
to 1 MiB. `WithAllowedHosts`
matches hostnames only (case-insensitive, port ignored; `*.example.com` matches strict
subdomains, not the apex) and an empty allowlist denies everything.
:::

With `WithSigningSecret`, every request carries `X-Outbox-Timestamp` (unix seconds) and
`X-Outbox-Signature: sha256=<hex>` where the hex is `HMAC-SHA256(secret, timestamp + "." + body)`
over the **raw** request body. The two headers are written after per-message `X-Outbox-*`
headers, so a message header can never override them. A receiver verifies with a
constant-time compare and a timestamp tolerance:

```go
import (
    "crypto/hmac"
    "crypto/sha256"
    "encoding/hex"
    "net/http"
    "strconv"
    "time"

    "go-mink.dev/outbox/webhook"
)

func verify(r *http.Request, rawBody []byte, secret []byte) bool {
    ts := r.Header.Get(webhook.HeaderTimestamp) // "X-Outbox-Timestamp"
    sec, err := strconv.ParseInt(ts, 10, 64)
    if err != nil {
        return false
    }
    if skew := time.Now().Unix() - sec; skew < -300 || skew > 300 { // ±5 min replay window
        return false
    }
    mac := hmac.New(sha256.New, secret)
    mac.Write([]byte(ts + "."))
    mac.Write(rawBody) // the body bytes exactly as received, before any JSON decoding
    want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
    return hmac.Equal([]byte(want), []byte(r.Header.Get(webhook.HeaderSignature))) // "X-Outbox-Signature"
}
```

**Kafka Publisher** - Apache Kafka delivery:
```go
import "go-mink.dev/outbox/kafka"

pub := kafka.New(
    kafka.WithBrokers("broker1:9092", "broker2:9092"),
    kafka.WithBatchTimeout(100 * time.Millisecond),
    kafka.WithTLS(&tls.Config{MinVersion: tls.VersionTLS12}),          // default is PLAINTEXT
    kafka.WithSASL(plain.Mechanism{Username: user, Password: pass}),   // github.com/segmentio/kafka-go/sasl/plain; pair with TLS
)
// Destination format: "kafka:topic-name"
// Without WithTLS / WithSASL the publisher talks PLAINTEXT and unauthenticated.
// kafka.WithTransport(t) injects a custom *kafka.Transport; apply it BEFORE
// WithTLS/WithSASL — it replaces whatever transport was configured so far.
```

**SNS Publisher** - AWS SNS delivery:
```go
import "go-mink.dev/outbox/sns"

pub := sns.New(
    sns.WithSNSClient(snsClient),
    sns.WithMessageGroupID("orders"),
)
// Destination format: "sns:arn:aws:sns:us-east-1:123456:topic"
// Outbox headers become SNS message attributes. A name starting with "AWS." or
// "Amazon." is rejected with ErrReservedAttribute (SNS reads those as delivery
// directives — SMS sender id, max price, push type) unless
// sns.WithAllowReservedAttributes() is set; a name outside [A-Za-z0-9_.-] /
// 1–256 chars fails with ErrInvalidAttributeName. Other messages in the batch
// are still delivered.
```

### Outbox Stores

**PostgreSQL** (production):
```go
import "go-mink.dev/adapters/postgres"

outboxStore := postgres.NewOutboxStore(db,
    postgres.WithOutboxSchema("myapp"),
    postgres.WithOutboxTableName("outbox_messages"),
)
if err := outboxStore.Initialize(ctx); err != nil {
    log.Fatal(err)
}
```

The PostgreSQL implementation uses `SELECT ... FOR UPDATE SKIP LOCKED` for concurrent-safe message claiming.

**In-Memory** (testing):
```go
import "go-mink.dev/adapters/memory"

outboxStore := memory.NewOutboxStore()
```

### Atomic Append with Outbox

PostgreSQL uses a shared transaction for the append and scheduling. Pass a
compatible outbox store using that database. The memory adapter holds its
event lock during scheduling and append. Use the paired memory store for
tests. Neither path includes publication or the best-effort subject index.

Without `adapters.OutboxAppender`, the wrapper appends events first and
schedules separately. A scheduling error then means the events are already
durable. Reconcile the missing messages before retrying. When atomic
scheduling is a requirement, check the capability at startup.

```go
if _, ok := adapters.Resolve[adapters.OutboxAppender](store.Adapter()); !ok {
    return errors.New("atomic outbox scheduling required")
}
```

Direct and routed writes share serializer validation, first-use registration
and aggregate bookkeeping. Register event types explicitly for replay in a
fresh process. Use JSON with PostgreSQL and create the outbox from the same
pool as the adapter. A route transformation error aborts the write.

### Metrics Integration

```go
import "go-mink.dev/middleware/metrics"

m := metrics.New(metrics.WithMetricsServiceName("order-service"))

processor := mink.NewOutboxProcessor(outboxStore,
    mink.WithOutboxMetrics(m),
    // ...
)

// Available metrics:
// - outbox_messages_processed_total (labels: destination, status)
// - outbox_messages_failed_total (labels: destination)
//   The "destination" label value is the PUBLISHER PREFIX (text before the first
//   ':' — "webhook", "kafka", "sns"): the OutboxProcessor hands OutboxMetrics the
//   prefix, never the full destination, so a store full of distinct URLs, or a
//   poisoned row, cannot create unbounded time series. A message whose prefix has
//   NO registered publisher is stored, uncontrolled data ("tenant-123:https://…", a
//   typo), so its failure is recorded under the fixed mink.UnregisteredDestinationLabel
//   ("unregistered") instead — the label set is bounded by the registered publishers
//   plus that one value; the "No publisher for destination" log line identifies the row
//   by message id, destination digest and length only, never by the prefix or the value.
//   (The metrics package records the value it is given verbatim; there is no
//   option to label by full destination. Avoid a publisher named "unregistered".)
// - outbox_messages_dead_lettered_total
// - outbox_batch_duration_seconds
// - outbox_pending_messages (gauge)
```

### Dead Letter Handling

Messages that exceed `MaxRetries` are moved to the dead letter queue during the processor's maintenance cycle.

```go
// Retrieve dead-lettered messages for manual inspection
deadLetters, err := outboxStore.GetDeadLetterMessages(ctx, 100)
for _, msg := range deadLetters {
    log.Printf("Dead letter: %s (destination: %s, error: %s)",
        msg.ID, msg.Destination, msg.LastError)
}
```

### PostgreSQL Schema

Use `OutboxStore.Initialize(ctx)` to install the configured table, indexes,
delivery status, attempt counts and timestamps. The processor relies on
the attempt timestamp to reclaim stale work. Inspect the active table with
`\d myapp.outbox_messages` in psql for the configuration above.

---

## Field-Level Encryption

Protect sensitive PII fields at rest with envelope encryption. go-mink encrypts individual JSON fields while keeping non-sensitive data queryable, and supports crypto-shredding for GDPR compliance.

### How Envelope Encryption Works

```
Per event:
1. GenerateDataKey(masterKeyID) -> DEK plaintext + encrypted DEK    [1 provider call]
2. AES-256-GCM encrypt each field with DEK plaintext               [local, fast]
3. Store encrypted DEK in metadata                                  [persisted]
4. Zero DEK plaintext                                               [security]

On load:
1. DecryptDataKey(masterKeyID, encryptedDEK) -> DEK plaintext       [1 provider call]
2. AES-256-GCM decrypt each field with DEK plaintext               [local, fast]
3. Zero DEK plaintext                                               [security]
```

### Configuration

```go
import (
    "go-mink.dev"
    "go-mink.dev/encryption"
    "go-mink.dev/encryption/local"
)

// Create encryption provider
provider := local.New(
    local.WithKey("master-1", masterKey),
    local.WithKey("tenant-A", tenantAKey),
    local.WithKey("tenant-B", tenantBKey),
)
defer provider.Close()

// Configure field-level encryption
encConfig := mink.NewFieldEncryptionConfig(
    mink.WithEncryptionProvider(provider),
    mink.WithDefaultKeyID("master-1"),

    // Encrypt specific fields per event type
    mink.WithEncryptedFields("CustomerCreated", "email", "phone", "ssn"),
    mink.WithEncryptedFields("AddressUpdated", "address.street", "address.zip"),

    // Per-tenant keys (multi-tenant applications)
    mink.WithTenantKeyResolver(func(tenantID string) string {
        return "tenant-" + tenantID
    }),

    // Crypto-shredding handler
    mink.WithDecryptionErrorHandler(func(err error, eventType string, metadata mink.Metadata) error {
        if errors.Is(err, encryption.ErrKeyRevoked) {
            return nil // Skip decryption, return encrypted data
        }
        return err
    }),
)

// Create event store with encryption
store := mink.New(adapter, mink.WithFieldEncryption(encConfig))
store.RegisterEvents(CustomerCreated{}, AddressUpdated{})
```

### Encryption Providers

| Provider | Package | Use Case | Key Storage |
|----------|---------|----------|-------------|
| **Local** | `encryption/local` | Testing, development | In-memory (process lifetime) |
| **AWS KMS** | `encryption/kms` | Production (AWS) | AWS KMS managed keys |
| **Vault Transit** | `encryption/vault` | Production (self-hosted) | HashiCorp Vault |

```go
// Local provider -- AES-256-GCM, in-memory keys
provider := local.New(local.WithKey("key-1", key))

// AWS KMS provider -- uses kms.GenerateDataKey API. Stamp key ARNs, not aliases: ids
// are resolved via DescribeKey AT CALL TIME, so a re-pointed alias changes
// what RevokeKey/IsRevoked act on (a missing alias is kms.ErrAliasNotFound, never Revoked). A CMK pending deletion is SoftRevoked (UnrevokeKey
// cancels it; a permanently deleted key yields *kms.KeyPermanentlyDeletedError), and
// context-free calls are bounded by WithRevocationTimeout.
provider := kms.New(kms.WithKMSClient(awsKMSClient), kms.WithRevocationTimeout(30*time.Second))

// Vault Transit provider -- DEK generated locally, encrypted via Vault. Key names are
// validated (non-empty, no "/", no control bytes, not "." / "..") and url.PathEscape'd
// before any request reaches the client; RevokeKey/IsRevoked are bounded by
// vault.WithRevocationTimeout (default 30s).
provider := vault.New(vault.WithVaultClient(vaultClient))
```

### Crypto-Shredding (GDPR)

Revoking a tenant key affects every record using it. To erase one subject,
first establish which keys are safe to retire. The [governance
guide](/docs/security#blast-radius-guard-per-tenant-keys) covers shared keys,
derived records, certificates and rollback limits. Revocation can be
recoverable. A pending KMS deletion is `SoftRevoked` and an unconfirmed
missing key is a lookup error. An injected `kms.KMSDeletionConfirmer` can
verify completed destruction against independent evidence.

### Metadata Storage

Encryption metadata is stored in `Metadata.Custom` with `$`-prefixed keys (no DB schema changes):

| Key | Value |
|-----|-------|
| `$encrypted_fields` | `["email","phone"]` |
| `$encryption_key_id` | `"master-1"` |
| `$encrypted_dek` | Base64-encoded encrypted DEK |
| `$encryption_algorithm` | `"AES-256-GCM"` |

These four keys are **library-owned**: `Append` / `SaveAggregate` strip any caller-supplied
copy from `Metadata.Custom` before stamping (`mink.SanitizeReservedMetadata`), so metadata
from an untrusted writer cannot forge the envelope or redirect decryption to another key.
Decryption **fails closed** — a listed field that is missing or not a string returns
`ErrDecryptionFailed` instead of passing through — and integers above 2^53 in an encrypted
event survive the round trip exactly.

### Integration with Event Versioning

Encryption and upcasting work together seamlessly. The pipeline order is:

```
Save:  Serialize -> Schema Stamp -> Encrypt -> Persist
Load:  Load -> Decrypt -> Upcast -> Deserialize
```

Encrypted fields are decrypted **before** upcasters run, so upcasters can transform plaintext field values normally.

---

## Data Export (GDPR)

Export personal data for GDPR Article 15 (right to access) and Article 20 (right to data portability). The `DataExporter` collects events belonging to a data subject, decrypts encrypted fields via the event store's pipeline, and returns them in a portable format.

### Core Types

```go
// DataExporter handles GDPR data export
type DataExporter struct { /* ... */ }

// DataExporterOption configures a DataExporter
func WithExportBatchSize(size int) DataExporterOption  // Events per scan batch (default: 1000)
func WithExportLogger(l Logger) DataExporterOption

// ExportRequest describes what to export
type ExportRequest struct {
    SubjectID string        // Required: identifies the data subject
    Streams   []string      // Stream IDs (efficient, no scan)
    Filter    ExportFilter  // Filter function (scan all events)
    FromTime  *time.Time    // Optional: events at or after this time
    ToTime    *time.Time    // Optional: events at or before this time
}

// ExportResult contains the exported data
type ExportResult struct {
    SubjectID     string
    Events        []ExportedEvent
    Streams       []string        // Unique stream IDs
    TotalEvents   int
    RedactedCount int             // Events that couldn't be decrypted
    ExportedAt    time.Time
}

// ExportedEvent represents a single event in the export
type ExportedEvent struct {
    StreamID       string
    EventType      string
    Data           interface{}       // nil when Redacted
    RawData        []byte            // Processed JSON, or original bytes if redacted
    Metadata       ExportedMetadata  // Non-PII metadata only
    Version        int64
    GlobalPosition uint64
    Timestamp      time.Time
    Redacted       bool              // True when key was revoked
}
```

### Enumeration Strategies

**Stream-based** -- provide explicit stream IDs (efficient, no full scan):

```go
exporter := mink.NewDataExporter(store)

result, err := exporter.Export(ctx, mink.ExportRequest{
    SubjectID: "user-123",
    Streams:   []string{"Customer-user-123", "Order-ord-1", "Order-ord-2"},
})
// With Streams and a nil Filter the exporter keeps the events attributed to SubjectID and
// the events nobody can attribute: events tagged ($subjects) for OTHER subjects are dropped,
// and so are untagged events the store's SubjectTagger attributes to other subjects only;
// untagged events nobody can attribute are kept. Without a tagger this is exactly
// SubjectOrUntaggedFilter(SubjectID).
// Pass an explicit Filter (e.g. FilterByStreams(...)) to export a whole stream deliberately.
```

**Scan-based** uses `adapters.EventInventoryAdapter` when available,
otherwise the subscription feed and committed head. The fallback needs
a complete prefix and quiescent writes. A scan that cannot prove
completion can fail with `mink.ErrIncompleteInventory`.

```go
result, err := exporter.Export(ctx, mink.ExportRequest{
    SubjectID: "tenant-A-data",
    Filter:    mink.FilterByTenantID("A"),
})
```

### Built-in Filters

```go
mink.FilterByTenantID("tenant-A")                          // By tenant ID
mink.FilterByUserID("user-123")                             // By user ID
mink.FilterByStreamPrefix("Customer-")                      // By stream prefix ("user-1" also matches "user-10")
mink.FilterByStreams("Customer-user-123", "Order-ord-1")    // By exact stream IDs
mink.FilterByStreamCategory("Customer")                     // By category (text before the first '-')
mink.FilterByMetadata("department", "sales")                // By custom metadata
mink.FilterByEventTypes("CustomerCreated", "OrderPlaced")   // By event type
mink.SubjectOrUntaggedFilter("user-123")                    // Tagged for the subject, or untagged (persisted tags only)

// Combine filters with AND logic
mink.CombineFilters(
    mink.FilterByTenantID("A"),
    mink.FilterByEventTypes("OrderPlaced"),
)
```

Filters **fail closed**: an empty selector (`FilterByTenantID("")`, `FilterByUserID("")`,
`FilterByStreamPrefix("")`, `FilterByMetadata` with an empty key or value) matches
*nothing*, `CombineFilters()` with no filters matches nothing, and a `nil` filter inside
`CombineFilters` matches nothing rather than panicking.

### Streaming Export

For large exports that shouldn't be held in memory, use `ExportStream`:

```go
err := exporter.ExportStream(ctx, mink.ExportRequest{
    SubjectID: "user-123",
    Streams:   []string{"Customer-user-123"},
}, func(ctx context.Context, event mink.ExportedEvent) error {
    if event.Redacted {
        // Key was revoked -- log redaction
        return nil
    }
    // Write to JSON file, S3, API response, etc.
    return writeEvent(event)
})
```

### Crypto-Shredding Integration

When encrypted events cannot be decrypted (key revoked via crypto-shredding), the exporter marks them as `Redacted=true` with `nil` Data. Non-PII fields (stream ID, event type, timestamp, metadata) remain available.

```go
// Revoke key (GDPR deletion request)
provider.RevokeKey("tenant-B")

// Export still works -- redacted events are included
result, _ := exporter.Export(ctx, mink.ExportRequest{
    SubjectID: "bob-1",
    Streams:   []string{"Customer-bob-1"},
})

for _, e := range result.Events {
    if e.Redacted {
        fmt.Printf("Redacted: %s (%s)\n", e.EventType, e.Timestamp)
    }
}
// result.RedactedCount == 1
```

### Error Handling

```go
// Sentinel errors
mink.ErrSubjectIDRequired      // SubjectID was empty
mink.ErrNoExportSources        // Neither Streams nor Filter provided
mink.ErrExportScanNotSupported // Neither event inventory nor subscription feed is available

// Typed error for detailed info
var exportErr *mink.ExportError
if errors.As(err, &exportErr) {
    fmt.Printf("Export failed for %s: %v\n", exportErr.SubjectID, exportErr.Cause)
}

// errors.Is compatibility
errors.Is(err, mink.ErrExportFailed) // true for any ExportError
```

---

Next: [Testing →](/docs/guide/testing)
