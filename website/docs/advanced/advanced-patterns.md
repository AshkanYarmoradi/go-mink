---
title: Advanced Patterns
sidebar_position: 8
---

# Advanced Patterns

---

## Command Bus & CQRS

Complete CQRS pattern implementation with first-class Command support.

### Command Definition

```go
// Command represents intent to change state
type Command interface {
    CommandType() string
    Validate() error
}

// CommandBase provides common functionality (embed in your commands)
type CommandBase struct {
    id            string
    correlationID string
    causationID   string
    tenantID      string
    metadata      map[string]string
}

// CommandBase methods
func (c *CommandBase) GetID() string                   { return c.id }
func (c *CommandBase) SetID(id string)                 { c.id = id }
func (c *CommandBase) GetCorrelationID() string        { return c.correlationID }
func (c *CommandBase) SetCorrelationID(id string)      { c.correlationID = id }
func (c *CommandBase) GetCausationID() string          { return c.causationID }
func (c *CommandBase) SetCausationID(id string)        { c.causationID = id }
func (c *CommandBase) GetTenantID() string             { return c.tenantID }
func (c *CommandBase) SetTenantID(id string)           { c.tenantID = id }
func (c *CommandBase) GetMetadata() map[string]string  { return c.metadata }
func (c *CommandBase) SetMetadata(m map[string]string) { c.metadata = m }

// Example command with validation
type CreateOrder struct {
    mink.CommandBase
    CustomerID string `json:"customerId"`
    Items      []Item `json:"items"`
}

func (c CreateOrder) CommandType() string { return "CreateOrder" }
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

// Or use struct-based handler implementing CommandHandler interface
type CreateOrderHandler struct {
    store *mink.EventStore
}

func (h *CreateOrderHandler) CommandType() string { return "CreateOrder" }

func (h *CreateOrderHandler) Handle(ctx context.Context, cmd mink.Command) (mink.CommandResult, error) {
    c := cmd.(CreateOrder)
    // ... implementation
    return mink.NewSuccessResult("order-123", 1), nil
}
```

### AggregateHandler (Combined Load/Save)

```go
// AggregateHandler automatically loads/saves aggregates
handler := mink.NewAggregateHandler[CreateOrder, *Order](
    store,
    func(cmd CreateOrder) string {
        return cmd.OrderID // Aggregate ID from command
    },
    func() *Order {
        return NewOrder("") // Aggregate factory
    },
    func(ctx context.Context, agg *Order, cmd CreateOrder) error {
        return agg.Create(cmd.CustomerID, cmd.Items)
    },
)
```

### Command Bus

```go
// Create command bus
bus := mink.NewCommandBus()

// Register handlers
bus.Register(handler)                                    // Struct handler
bus.RegisterFunc("CreateOrder", handleFunc)             // Function handler

// Dispatch command
result, err := bus.Dispatch(ctx, CreateOrder{
    CustomerID: "cust-123",
    Items:      []Item{{SKU: "WIDGET-01", Qty: 2}},
})

// CommandResult contains execution results
type CommandResult struct {
    AggregateID string          // ID of affected aggregate
    Version     int64           // New version after command
    Events      []interface{}   // Events produced
    Data        interface{}     // Optional return data
}

// Helper constructor
result := mink.NewSuccessResult("order-123", 1)
```

### Command Middleware Pipeline

```go
bus := mink.NewCommandBus()

// Add middleware (executed in order)
bus.Use(mink.ValidationMiddleware())      // Validate commands
bus.Use(mink.RecoveryMiddleware())        // Panic recovery
bus.Use(mink.LoggingMiddleware(logger))   // Log commands
bus.Use(mink.MetricsMiddleware(metrics))  // Record metrics
bus.Use(mink.TimeoutMiddleware(5*time.Second))  // Timeout
bus.Use(mink.RetryMiddleware(3, time.Second))   // Retry on failure
bus.Use(mink.CorrelationIDMiddleware(nil))      // Auto-generate correlation ID
bus.Use(mink.CausationIDMiddleware())           // Track causation chain
// Multi-tenancy: the tenant must already be on the context, put there by your auth
// layer via mink.WithTenantID AFTER verifying the principal — never copied from a client
// header. required=true rejects the command when no tenant is known. (The extractor
// argument reads a tenant from the command itself; use it only for trusted callers.)
bus.Use(mink.TenantMiddleware(nil, true))
```

### Built-in Middleware Reference

| Middleware | Description |
|-----------|-------------|
| `ValidationMiddleware()` | Calls `cmd.Validate()` before handling |
| `RecoveryMiddleware()` / `RecoveryMiddlewareWithOptions(opts...)` | Catches panics and returns `PanicError`; `Value` holds only a `PanicValueSummary` (the panic value's type, plus its message for a Go runtime error) and `CommandData` holds only the command type and aggregate id — `RecoveryMiddlewareWithOptions(mink.WithPanicValueCapture())` / `(mink.WithPanicCommandCapture())` opt into the raw value / full command JSON |
| `LoggingMiddleware(logger)` | Logs command start/end with timing |
| `MetricsMiddleware(metrics)` | Records command count, duration, errors |
| `TimeoutMiddleware(duration)` | Adds context timeout |
| `RetryMiddleware(attempts, delay)` | Retries on transient failures |
| `CorrelationIDMiddleware(generator)` | Sets/generates correlation ID (a random v4 UUID when `generator` is nil) |
| `CausationIDMiddleware()` | Tracks event causation chain |
| `TenantMiddleware(extractor, required)` | Uses the tenant already on the context (set server-side by your auth layer via `WithTenantID`); otherwise reads it from the command via `extractor`; fails validation when `required` and none is found |
| `IdempotencyMiddleware(config)` | Prevents duplicate processing (keys scoped per tenant by default) |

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

Prevent duplicate command processing - essential for reliability.

### Idempotency Store Interface

```go
// IdempotencyStore tracks processed commands
type IdempotencyStore interface {
    // Store records a command execution result
    Store(ctx context.Context, key string, response []byte, expiration time.Duration) error

    // Get retrieves a previously stored result
    Get(ctx context.Context, key string) ([]byte, error)

    // Close releases resources
    Close() error
}
```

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

store, err := postgres.NewIdempotencyStore(connStr)
if err != nil {
    log.Fatal(err)
}
defer store.Close()

// Initialize schema (run once)
if err := store.Initialize(ctx); err != nil {
    log.Fatal(err)
}

// Use with middleware
bus.Use(mink.IdempotencyMiddleware(mink.DefaultIdempotencyConfig(store)))
```

### Idempotency Key Generation

```go
// Commands can implement IdempotentCommand for custom keys
type IdempotentCommand interface {
    Command
    IdempotencyKey() string
}

// Example with explicit idempotency key
type CreateOrder struct {
    mink.CommandBase
    ClientRequestID string `json:"clientRequestId"` // Client-provided
    CustomerID      string `json:"customerId"`
}

func (c CreateOrder) IdempotencyKey() string {
    if c.ClientRequestID != "" {
        return c.ClientRequestID
    }
    return "" // Fall back to auto-generation
}

// Auto-generated keys use SHA256 hash of command content
// Format: "CreateOrder:<hash>". A command that cannot be JSON-serialized yields ""
// — "no idempotency guarantee": the middleware passes it straight through to the
// handler and stores nothing, rather than deduplicating it against a shared key.
// (An IdempotencyKey() that returns "" likewise falls back to the content hash.)
```

### Idempotency Configuration

```go
// IdempotencyConfig controls middleware behavior
type IdempotencyConfig struct {
    Store          IdempotencyStore     // Required: storage backend
    TTL            time.Duration        // Optional: result expiration (default: 24h)
    ReservationTTL time.Duration        // Optional: in-flight reservation lease, bounds how long a duplicate is blocked (default: 5m)
    KeyGenerator   func(Command) string // Optional: custom key generator (default: GetIdempotencyKey)
    Scope          func(ctx context.Context, cmd Command) string // Optional: principal scope, stored as "<scope>|<key>" (default: DefaultIdempotencyScope = tenant from context)
    StoreErrors    bool                 // Optional: replay stored failures instead of retrying (default: false)
    FailClosed     bool                 // Optional: fail the command if the store is down (default: false)
    SkipCommands   []string             // Optional: command types that bypass the idempotency check
}

// Use default configuration
config := mink.DefaultIdempotencyConfig(store)
bus.Use(mink.IdempotencyMiddleware(config))

// Or customize
config := mink.IdempotencyConfig{
    Store: store,
    TTL:   1 * time.Hour,
    KeyGenerator: func(cmd mink.Command) string {
        // Custom key generation
        return fmt.Sprintf("%s:%s", cmd.CommandType(), extractKey(cmd))
    },
}
bus.Use(mink.IdempotencyMiddleware(config))
```

#### Fail-closed on store outage

By default the middleware is **fail-open**: if the idempotency store is
unavailable, the command still runs (favoring availability over the
exactly-once guarantee). For commands where a duplicate is worse than a
rejection (payments, transfers), set `FailClosed: true` so a store outage
fails the command instead of allowing a possible duplicate:

```go
config := mink.IdempotencyConfig{
    Store:      store,
    TTL:        1 * time.Hour,
    FailClosed: true, // store error => command fails (no duplicate slips through)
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

Before upgrading, identify both scoped and unscoped legacy keys containing
`:sha256:` anywhere, along with any records where an unscoped key could have
collided with a scope-like prefix. Drain outstanding requests and let these
entries expire, or migrate them using trusted ownership data and the original
keys with `mink.EffectiveIdempotencyKey`. Avoid mixing old and new middleware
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
-- Created by store.Initialize(ctx)
CREATE TABLE IF NOT EXISTS mink_idempotency (
    key VARCHAR(255) PRIMARY KEY,
    command_type VARCHAR(255) NOT NULL,
    aggregate_id VARCHAR(255),
    version BIGINT,
    response JSONB,
    error TEXT,
    success BOOLEAN NOT NULL DEFAULT false,
    processed_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_mink_idempotency_expires_at
    ON mink_idempotency(expires_at);
```

---

## Correlation & Causation Tracking

Track request flow through distributed systems.

### Correlation ID

Links all events/commands from a single external request.

```go
// Middleware auto-generates or propagates correlation ID
bus.Use(mink.CorrelationIDMiddleware(nil)) // nil = random v4 UUID (uuid.NewString), not guessable

// Or provide custom generator
bus.Use(mink.CorrelationIDMiddleware(func() string {
    return fmt.Sprintf("req-%d", time.Now().UnixNano())
}))

// Access in handler
func (h *Handler) Handle(ctx context.Context, cmd mink.Command) (mink.CommandResult, error) {
    correlationID := cmd.(interface{ GetCorrelationID() string }).GetCorrelationID()
    // Use for logging, tracing, etc.
}
```

### Causation ID

Links events to the command/event that caused them.

```go
// Middleware automatically sets causation ID
bus.Use(mink.CausationIDMiddleware())

// Access in handler
func (h *Handler) Handle(ctx context.Context, cmd mink.Command) (mink.CommandResult, error) {
    causationID := cmd.(interface{ GetCausationID() string }).GetCausationID()
    // The causation ID is the ID of the previous command in the chain
}
```

### Metadata Propagation

```go
// Commands carry metadata through the system
type CreateOrder struct {
    mink.CommandBase
    CustomerID string
}

// Set metadata before dispatch
cmd := CreateOrder{CustomerID: "cust-123"}
cmd.SetCorrelationID("external-request-id")
cmd.SetMetadata(map[string]string{
    "source": "web-api",
    "version": "v2",
})

result, err := bus.Dispatch(ctx, cmd)
```

---

## Saga / Process Manager

Orchestrate long-running business processes across aggregates. Sagas coordinate operations that span multiple aggregates or external services, providing compensation (rollback) when things go wrong.

### Core Interfaces

```go
// Saga defines the interface for saga implementations.
// A saga coordinates long-running business processes across multiple aggregates.
type Saga interface {
    // SagaID returns the unique identifier for this saga instance.
    SagaID() string

    // SagaType returns the type of this saga (e.g., "OrderFulfillment").
    SagaType() string

    // Status returns the current status of the saga.
    Status() SagaStatus

    // SetStatus sets the saga status.
    SetStatus(status SagaStatus)

    // CurrentStep returns the current step number (0-based).
    CurrentStep() int

    // SetCurrentStep sets the current step number.
    SetCurrentStep(step int)

    // CorrelationID returns the correlation ID for this saga.
    CorrelationID() string

    // SetCorrelationID sets the correlation ID.
    SetCorrelationID(id string)

    // HandledEvents returns the list of event types this saga handles.
    HandledEvents() []string

    // HandleEvent processes an event and returns commands to dispatch.
    HandleEvent(ctx context.Context, event StoredEvent) ([]Command, error)

    // Compensate is called when the saga needs to rollback.
    Compensate(ctx context.Context, failedStep int, failureReason error) ([]Command, error)

    // IsComplete returns true if the saga has completed successfully.
    IsComplete() bool

    // StartedAt returns when the saga started.
    StartedAt() time.Time

    // CompletedAt returns when the saga completed (nil if not completed).
    CompletedAt() *time.Time

    // Data returns the saga's internal state as a map.
    Data() map[string]interface{}

    // SetData restores the saga's internal state from a map.
    SetData(data map[string]interface{})

    // Version returns the saga version for optimistic concurrency.
    Version() int64
}

// SagaStatus represents the current status of a saga.
type SagaStatus int

const (
    SagaStatusStarted      SagaStatus = iota  // Saga has started
    SagaStatusRunning                         // Actively processing
    SagaStatusCompleted                       // Completed successfully
    SagaStatusFailed                          // Failed without compensation
    SagaStatusCompensating                    // Executing compensation
    SagaStatusCompensated                     // Compensated after failure
)

// SagaState represents the persisted state of a saga.
type SagaState struct {
    ID              string                 `json:"id"`
    Type            string                 `json:"type"`
    CorrelationID   string                 `json:"correlationId,omitempty"`
    Status          SagaStatus             `json:"status"`
    CurrentStep     int                    `json:"currentStep"`
    Data            map[string]interface{} `json:"data,omitempty"`
    ProcessedEvents []string               `json:"processedEvents,omitempty"` // For idempotency
    Steps           []SagaStep             `json:"steps,omitempty"`
    StartedAt       time.Time              `json:"startedAt"`
    UpdatedAt       time.Time              `json:"updatedAt"`
    CompletedAt     *time.Time             `json:"completedAt,omitempty"`
    FailureReason   string                 `json:"failureReason,omitempty"`
    Version         int64                  `json:"version"`
}

// SagaStore defines the interface for saga persistence.
type SagaStore interface {
    Save(ctx context.Context, state *SagaState) error
    Load(ctx context.Context, sagaID string) (*SagaState, error)
    FindByCorrelationID(ctx context.Context, correlationID string) (*SagaState, error)
    FindByType(ctx context.Context, sagaType string, statuses ...SagaStatus) ([]*SagaState, error)
    Delete(ctx context.Context, sagaID string) error
    Close() error
}

// Optional (adapters.SagaCorrelationTypeFinder; the memory and PostgreSQL stores
// implement it). SagaManager prefers it, so two saga TYPES can share one
// correlation id. Without it, a correlation id already owned by a saga of a
// different type fails with ErrSagaTypeMismatch (*SagaTypeMismatchError) instead
// of hydrating from — and overwriting — the other saga's row.
type SagaCorrelationTypeFinder interface {
    FindByCorrelationIDAndType(ctx context.Context, correlationID, sagaType string) (*SagaState, error)
}
```

### SagaBase - Default Implementation

```go
// Embed SagaBase in your saga types to get default behavior
type OrderFulfillmentSaga struct {
    mink.SagaBase  // Provides ID, Type, Status, Version management

    // Your saga-specific state
    OrderID        string
    CustomerID     string
    PaymentDone    bool
    InventoryDone  bool
}

func NewOrderFulfillmentSaga(id string) *OrderFulfillmentSaga {
    return &OrderFulfillmentSaga{
        SagaBase: mink.NewSagaBase(id, "OrderFulfillment"),
    }
}
```

### Example: Order Fulfillment Saga

```go
type OrderFulfillmentSaga struct {
    mink.SagaBase

    // Saga state
    OrderID         string
    CustomerID      string
    Items           []Item
    TotalAmount     float64

    // Step tracking
    PaymentReceived    bool
    InventoryReserved  bool
    ShipmentCreated    bool
}

func (s *OrderFulfillmentSaga) HandledEvents() []string {
    return []string{
        "OrderCreated",
        "PaymentReceived", "PaymentFailed",
        "InventoryReserved", "InventoryReservationFailed",
        "ShipmentCreated", "ShipmentFailed",
    }
}

func (s *OrderFulfillmentSaga) HandleEvent(ctx context.Context, event Event) ([]Command, error) {
    switch e := event.Data.(type) {

    case OrderCreated:
        // Step 1: Request payment
        s.OrderID = e.OrderID
        s.CustomerID = e.CustomerID
        s.Items = e.Items
        s.TotalAmount = e.TotalAmount
        return []Command{
            RequestPayment{
                OrderID:    s.OrderID,
                CustomerID: s.CustomerID,
                Amount:     s.TotalAmount,
            },
        }, nil

    case PaymentReceived:
        // Step 2: Reserve inventory
        s.PaymentReceived = true
        return []Command{
            ReserveInventory{
                OrderID: s.OrderID,
                Items:   s.Items,
            },
        }, nil

    case PaymentFailed:
        // Saga failed at step 1 - no compensation needed
        return nil, &SagaFailedError{Step: 1, Reason: e.Reason}

    case InventoryReserved:
        // Step 3: Create shipment
        s.InventoryReserved = true
        return []Command{
            CreateShipment{
                OrderID: s.OrderID,
                Items:   s.Items,
            },
        }, nil

    case InventoryReservationFailed:
        // Saga failed at step 2 - compensate payment
        return nil, &SagaFailedError{Step: 2, Reason: e.Reason}

    case ShipmentCreated:
        // Saga complete!
        s.ShipmentCreated = true
        return []Command{
            CompleteOrder{OrderID: s.OrderID},
        }, nil

    case ShipmentFailed:
        // Saga failed at step 3 - compensate inventory and payment
        return nil, &SagaFailedError{Step: 3, Reason: e.Reason}
    }

    return nil, nil
}

func (s *OrderFulfillmentSaga) Compensate(ctx context.Context, failedStep int, err error) ([]Command, error) {
    var commands []Command

    // Compensate in reverse order
    if failedStep >= 3 && s.InventoryReserved {
        commands = append(commands, ReleaseInventory{
            OrderID: s.OrderID,
            Items:   s.Items,
        })
    }

    if failedStep >= 2 && s.PaymentReceived {
        commands = append(commands, RefundPayment{
            OrderID:    s.OrderID,
            CustomerID: s.CustomerID,
            Amount:     s.TotalAmount,
        })
    }

    commands = append(commands, FailOrder{
        OrderID: s.OrderID,
        Reason:  err.Error(),
    })

    return commands, nil
}

func (s *OrderFulfillmentSaga) IsComplete() bool {
    return s.PaymentReceived && s.InventoryReserved && s.ShipmentCreated
}
```

### Saga Manager

The SagaManager orchestrates saga lifecycle, event processing, and command dispatch. It provides:
- **Event correlation**: Routes events to the correct saga instances
- **Idempotency**: Automatically deduplicates events (stored in `ProcessedEvents`)
- **Concurrency control**: Per-saga locking with retry on conflicts
- **Compensation**: Triggers rollback commands when sagas fail

```go
// SagaManager orchestrates saga lifecycle
type SagaManager struct {
    store      SagaStore                        // Persists saga state
    eventSub   adapters.SubscriptionAdapter     // Event subscription
    commandBus *CommandBus                      // Dispatches commands
    registry   map[string]SagaFactory           // Creates saga instances
    handlers   map[string][]string              // Event -> Saga type mappings
}

// SagaManagerOption configures the manager
type SagaManagerOption func(*SagaManager)

// Create a new SagaManager
func NewSagaManager(store SagaStore, eventSub adapters.SubscriptionAdapter,
    commandBus *CommandBus, opts ...SagaManagerOption) *SagaManager

// Register a saga type with the manager
func (m *SagaManager) Register(sagaType string, factory SagaFactory, correlations ...SagaCorrelation)

// Start begins listening for events
func (m *SagaManager) Start(ctx context.Context) error

// Stop gracefully shuts down the manager
func (m *SagaManager) Stop() error

// Compensate manually triggers compensation for a saga
func (m *SagaManager) Compensate(ctx context.Context, sagaID string, reason error) error

// Resume resumes a stalled saga
func (m *SagaManager) Resume(ctx context.Context, sagaID string) error
```

### Usage Example

```go
// Create saga manager
manager := mink.NewSagaManager(
    sagaStore,
    postgresAdapter,  // SubscriptionAdapter
    commandBus,
    mink.WithSagaRetries(3),
    mink.WithSagaTimeout(5 * time.Minute),
)

// Register saga types
manager.Register("OrderFulfillment",
    func(id string) mink.Saga { return NewOrderFulfillmentSaga(id) },
    mink.SagaCorrelation{
        SagaType:       "OrderFulfillment",
        StartingEvents: []string{"OrderCreated"},
        CorrelationIDFunc: func(e mink.StoredEvent) string {
            return e.StreamID  // Correlate by order stream
        },
    },
)

// Start processing events
go manager.Start(ctx)
defer manager.Stop()
```

:::note Security note
- **Correlation ids are type-scoped.** A correlation id that already belongs to a saga of a
  *different* type is never hydrated into — or overwritten by — this saga: with a store that
  implements `FindByCorrelationIDAndType` both types coexist, otherwise processing fails
  with `mink.ErrSagaTypeMismatch` (the event loop logs it and continues; `StartSaga`
  returns it).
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

A saga can stall — an awaited event never arrives, or a downstream service goes
dark. `WithSagaTimeout` enables a background sweep that finds `Running` /
`Compensating` sagas whose last update is older than the timeout and drives them
into compensation, so resources are released instead of being held forever. The
sweep cadence is controlled by `WithSagaPollInterval`; the default timeout of `0`
disables the sweep entirely (it does not affect the primary, push-based event
subscription).

```go
manager := mink.NewSagaManager(sagaStore, subscriptionAdapter, commandBus,
    mink.WithSagaTimeout(5*time.Minute),    // stalled > 5m -> compensate
    mink.WithSagaPollInterval(30*time.Second), // sweep cadence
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
-- Saga state storage
CREATE TABLE mink_sagas (
    id VARCHAR(255) PRIMARY KEY,
    type VARCHAR(255) NOT NULL,
    correlation_id VARCHAR(255),
    status INT NOT NULL DEFAULT 0,
    current_step INT NOT NULL DEFAULT 0,
    data JSONB NOT NULL DEFAULT '{}',
    processed_events JSONB NOT NULL DEFAULT '[]',  -- For idempotency
    steps JSONB NOT NULL DEFAULT '[]',
    failure_reason TEXT,
    started_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    completed_at TIMESTAMPTZ,
    version BIGINT NOT NULL DEFAULT 0
);

-- Indexes for efficient querying
CREATE INDEX idx_sagas_correlation ON mink_sagas(correlation_id);
CREATE INDEX idx_sagas_type_status ON mink_sagas(type, status);
CREATE INDEX idx_sagas_started ON mink_sagas(started_at);

-- Partial indexes for active sagas
CREATE INDEX idx_sagas_running ON mink_sagas(type)
    WHERE status IN (0, 1, 4);  -- Started, Running, Compensating
```

### Testing Sagas

```go
import "go-mink.dev/testing/sagas"

func TestOrderFulfillmentSaga_HappyPath(t *testing.T) {
    saga := NewOrderFulfillmentSaga("saga-123")

    // Use the testing fixture
    adapter := sagas.NewMinkSagaAdapter(saga)

    sagas.TestSaga(t, adapter).
        GivenEvents(
            createOrderEvent("order-123", "customer-456"),
            paymentReceivedEvent("order-123"),
            inventoryReservedEvent("order-123"),
            shipmentCreatedEvent("order-123"),
        ).
        ThenCompleted().
        ThenCommands(
            RequestPayment{OrderID: "order-123"},
            ReserveInventory{OrderID: "order-123"},
            CreateShipment{OrderID: "order-123"},
            CompleteOrder{OrderID: "order-123"},
        )
}

func TestOrderFulfillmentSaga_Compensation(t *testing.T) {
    saga := NewOrderFulfillmentSaga("saga-123")
    adapter := sagas.NewMinkSagaAdapter(saga)

    sagas.TestCompensation(t, adapter).
        GivenFailureAfter(
            createOrderEvent("order-123", "customer-456"),
            paymentReceivedEvent("order-123"),
            inventoryReservationFailedEvent("order-123"),
        ).
        ThenCompensates(
            RefundPayment{OrderID: "order-123"},
            FailOrder{OrderID: "order-123"},
        )
}
```

---

## Audit Logging

Persist an immutable, queryable trail of every command via the audit middleware:

```go
auditStore := memory.NewAuditStore() // or postgres.NewAuditStoreFromAdapter(adapter)
bus.Use(mink.AuditMiddleware(mink.DefaultAuditConfig(auditStore)))

// Query the trail (filters AND together; a zero-value query returns all):
failed := false
entries, _ := auditStore.Find(ctx, mink.AuditQuery{Actor: "user-42", Success: &failed})
```

One `AuditEntry` is written per command — both successes and failures — capturing
the command type, actor, tenant, correlation/causation, aggregate, duration, and
outcome. Auditing is fail-open by default (a store outage never breaks command
processing); set `FailClosed` to surface audit-write failures. See the full
[Audit Logging guide](/docs/advanced/audit-logging) for the actor model, querying,
retention, and the PostgreSQL schema.

---

## Outbox Pattern

Reliable event publishing to external systems. The outbox pattern ensures messages are published atomically with events by writing them in the same database transaction, then delivering them asynchronously via a background processor.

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
    MoveToDeadLetter(ctx context.Context, maxAttempts int) (int64, error)
    GetDeadLetterMessages(ctx context.Context, limit int) ([]*OutboxMessage, error)
    Cleanup(ctx context.Context, olderThan time.Duration) (int64, error)
    Initialize(ctx context.Context) error
    Close() error
}
```

### EventStoreWithOutbox

Wraps an `EventStore` to automatically schedule outbox messages when events are appended. If the underlying adapter implements `OutboxAppender`, events and outbox messages are written atomically in the same transaction.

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

// Append events - outbox messages are scheduled automatically
err := esWithOutbox.Append(ctx, "Order-123", []interface{}{
    OrderCreated{OrderID: "123", CustomerID: "cust-456"},
})

// Or save aggregates - same automatic outbox scheduling
err = esWithOutbox.SaveAggregate(ctx, order)
```

### OutboxRoute Configuration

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

Background worker that polls for pending messages and delivers them via registered publishers.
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

Both the PostgreSQL and in-memory adapters implement `OutboxAppender`, so
`EventStoreWithOutbox` writes events and their outbox messages atomically — the
events and the messages are committed together, or neither is:

```go
// EventStoreWithOutbox detects OutboxAppender automatically and uses the
// atomic path. Outbox messages are scheduled BEFORE the events are written, so
// a version conflict or a scheduling failure leaves neither behind:
// - PostgreSQL adapter: single database transaction
// - In-memory adapter:  single critical section (schedule-first under one lock)
//
// No messages are published if the event append fails, and no events are
// written if scheduling the outbox messages fails.
```

An adapter that does **not** implement `OutboxAppender` falls back to a
non-atomic path: events are appended first, then outbox messages are scheduled
separately.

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

```sql
CREATE TABLE IF NOT EXISTS mink_outbox (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    aggregate_id VARCHAR(255) NOT NULL,
    event_type VARCHAR(255) NOT NULL,
    destination VARCHAR(255) NOT NULL,
    payload JSONB NOT NULL,
    headers JSONB DEFAULT '{}',
    status INT NOT NULL DEFAULT 0,
    attempts INT NOT NULL DEFAULT 0,
    max_attempts INT NOT NULL DEFAULT 5,
    last_error TEXT,
    scheduled_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_attempt_at TIMESTAMPTZ,
    processed_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Partial index for efficient pending message polling
CREATE INDEX idx_mink_outbox_pending ON mink_outbox (scheduled_at) WHERE status = 0;

-- Partial index for dead letter inspection
CREATE INDEX idx_mink_outbox_dead_letter ON mink_outbox (created_at) WHERE status = 4;
```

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

Revoke a tenant's encryption key to make the fields encrypted under it unrecoverable.
Only the fields listed in `WithEncryptedFields` are affected — everything else stays in
plaintext (see `e.Name` below). "Unrecoverable" is only as strong as the provider's
deletion: `local` zeroes the key immediately, but **AWS KMS** merely *schedules* deletion —
`CancelKeyDeletion` can restore the key during the 7–30 day pending window
(`WithPendingDeletionWindow`), so the data is reported as still recoverable until AWS
completes the deletion.

```go
// Before: tenant B data loads normally
events, _ := store.Load(ctx, "Customer-bob")
e := events[0].Data.(CustomerCreated)
fmt.Println(e.Email) // "bob@example.com"

// GDPR deletion request -- revoke the key
provider.RevokeKey("tenant-B")

// After: encrypted fields are unrecoverable
events, _ = store.Load(ctx, "Customer-bob")
e = events[0].Data.(CustomerCreated)
fmt.Println(e.Name)  // "Bob Jones" (not encrypted, still readable)
fmt.Println(e.Email) // "base64-gibberish..." (ciphertext; unrecoverable once the key material is destroyed)
```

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
    RawData        []byte            // Original bytes (encrypted when redacted)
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

**Scan-based** -- scan all events with a filter (requires `SubscriptionAdapter`):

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
mink.ErrExportScanNotSupported // Adapter doesn't implement SubscriptionAdapter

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
