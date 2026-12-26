---
title: Read Models
sidebar_position: 5
---

# Read Models & Projections

---

## Overview

Projections transform events into optimized read models. go-mink supports three projection strategies:

```
Events Stream                    Read Models
┌─────────────┐
│ OrderCreated│──┐              ┌─────────────────┐
├─────────────┤  │  Inline      │ OrderSummary    │
│ ItemAdded   │──┼─────────────►│ (same tx)       │
├─────────────┤  │              └─────────────────┘
│ ItemAdded   │──┤
├─────────────┤  │              ┌─────────────────┐
│ OrderShipped│──┼──────────────│ ShippingReport  │
└─────────────┘  │  Async       │ (background)    │
                 │              └─────────────────┘
                 │
                 │              ┌─────────────────┐
                 └──────────────│ LiveDashboard   │
                    Live        │ (real-time)     │
                                └─────────────────┘
```

## Projection Interfaces

### Base Projection Interface

All projections implement the base `Projection` interface:

```go
type Projection interface {
    // Name returns a unique identifier for this projection
    Name() string

    // HandledEvents returns the list of event types this projection handles
    HandledEvents() []string

    // Apply processes a single event
    Apply(ctx context.Context, event StoredEvent) error
}
```

### 1. Inline Projections

Updated synchronously when events are appended - **strongly consistent**.

```go
type InlineProjection interface {
    Projection
    // Inline projections are processed in the same execution context
}

// Example: Order Summary projection using ProjectionBase
type OrderSummaryProjection struct {
    mink.ProjectionBase  // Embeds name and handled events
    repo *mink.InMemoryRepository[OrderSummary]
}

func NewOrderSummaryProjection(repo *mink.InMemoryRepository[OrderSummary]) *OrderSummaryProjection {
    return &OrderSummaryProjection{
        ProjectionBase: mink.NewProjectionBase("OrderSummary",
            "OrderCreated", "ItemAdded", "OrderShipped"),
        repo: repo,
    }
}

func (p *OrderSummaryProjection) Apply(ctx context.Context, event mink.StoredEvent) error {
    switch event.Type {
    case "OrderCreated":
        var e OrderCreated
        if err := json.Unmarshal(event.Data, &e); err != nil {
            return err
        }
        return p.repo.Insert(ctx, &OrderSummary{
            OrderID:    e.OrderID,
            CustomerID: e.CustomerID,
            Status:     "Created",
            CreatedAt:  e.CreatedAt,
        })

    case "ItemAdded":
        var e ItemAdded
        if err := json.Unmarshal(event.Data, &e); err != nil {
            return err
        }
        return p.repo.Update(ctx, e.OrderID, func(s *OrderSummary) {
            s.ItemCount += e.Quantity
            s.TotalAmount += e.Price * float64(e.Quantity)
        })

    case "OrderShipped":
        var e OrderShipped
        if err := json.Unmarshal(event.Data, &e); err != nil {
            return err
        }
        return p.repo.Update(ctx, e.OrderID, func(s *OrderSummary) {
            s.Status = "Shipped"
            s.ShippedAt = &e.ShippedAt
        })
    }
    return nil
}
```

### 2. Async Projections

Processed in the background - **eventually consistent** but more scalable.

```go
type AsyncProjection interface {
    Projection

    // Batch processing for efficiency
    ApplyBatch(ctx context.Context, events []StoredEvent) error

    // Batch configuration
    BatchSize() int
}

// Example using AsyncProjectionBase
type AnalyticsProjection struct {
    mink.AsyncProjectionBase
    db *sql.DB
}

func NewAnalyticsProjection(db *sql.DB) *AnalyticsProjection {
    return &AnalyticsProjection{
        AsyncProjectionBase: mink.NewAsyncProjectionBase(
            "Analytics",
            100, // batch size
            "OrderCreated", "OrderCompleted",
        ),
        db: db,
    }
}

func (p *AnalyticsProjection) ApplyBatch(ctx context.Context, events []mink.StoredEvent) error {
    tx, _ := p.db.BeginTx(ctx, nil)
    defer tx.Rollback()

    for _, event := range events {
        switch event.Type {
        case "OrderCreated":
            tx.Exec(`
                INSERT INTO daily_stats (date, order_count)
                VALUES ($1, 1)
                ON CONFLICT (date) DO UPDATE
                SET order_count = daily_stats.order_count + 1
            `, event.Timestamp.Truncate(24*time.Hour))
        }
    }

    return tx.Commit()
}
```

### 3. Live Projections

Real-time subscriptions for dashboards and notifications.

```go
type LiveProjection interface {
    Projection

    // Called for each event in real-time
    OnEvent(ctx context.Context, event StoredEvent)
}

// Example using LiveProjectionBase
type DashboardProjection struct {
    mink.LiveProjectionBase
}

func NewDashboardProjection() *DashboardProjection {
    return &DashboardProjection{
        LiveProjectionBase: mink.NewLiveProjectionBase(
            "Dashboard",
            "OrderCreated", "OrderShipped",
        ),
    }
}

func (p *DashboardProjection) OnEvent(ctx context.Context, event mink.StoredEvent) {
    p.Send(fmt.Sprintf("Event %s on stream %s", event.Type, event.StreamID))
}

// Consume updates
func (p *DashboardProjection) Updates() <-chan string {
    return p.LiveProjectionBase.Updates()
}
```

## Projection Engine

The `ProjectionEngine` orchestrates all projection types:

```go
// Create checkpoint store for async projections
checkpointStore := memory.NewCheckpointStore()

// Create projection engine
engine := mink.NewProjectionEngine(store,
    mink.WithCheckpointStore(checkpointStore),
)

// Register inline projection (synchronous)
summaryProjection := NewOrderSummaryProjection(repo)
if err := engine.RegisterInline(summaryProjection); err != nil {
    log.Fatal(err)
}

// Register async projection (background)
analyticsProjection := NewAnalyticsProjection(db)
if err := engine.RegisterAsync(analyticsProjection, mink.AsyncOptions{
    BatchSize:    100,
    PollInterval: time.Second,
    // ExponentialBackoffRetry(maxRetries, baseDelay, maxDelay) — see "Retry Policy" below.
    RetryPolicy:  mink.ExponentialBackoffRetry(3, 100*time.Millisecond, 5*time.Second),
    // Optional resilience knobs (see the subsections below): ErrorClassifier for
    // transient-vs-poison classification, RestartPolicy for Faulted-worker self-healing.
}); err != nil {
    log.Fatal(err)
}

// Register live projection (real-time)
dashboardProjection := NewDashboardProjection()
if err := engine.RegisterLive(dashboardProjection); err != nil {
    log.Fatal(err)
}

// Start the engine
if err := engine.Start(ctx); err != nil {
    log.Fatal(err)
}
defer engine.Stop(ctx)

// Process events through projections
events, _ := store.LoadRaw(ctx, streamID, 0)
engine.ProcessInlineProjections(ctx, events)
engine.NotifyLiveProjections(ctx, events)
```

:::note Panics in inline projections
A panic inside an inline projection's `Apply` is recovered by
`ProcessInlineProjections`, logged (projection, event type, stream, position, and the panic
value reduced to `mink.PanicValueSummary` — its type, plus the message only for a Go runtime
error), and returned as a `*ProjectionError` (`errors.Is(err, mink.ErrProjectionFailed)`)
that names the projection and event but never the payload — the same contract the async
and live paths have, which likewise log and wrap only the summary (visible for async
workers as `ProjectionStatus.Error`) — instead of unwinding into the caller's append.
:::

### Idle polling

Async projections use a fixed polling interval by default. To reduce reads on
quiet feeds, pass `mink.WithAsyncIdleBackoff(time.Second)` to
`mink.NewProjectionEngine`. Each worker doubles its interval on an empty read
up to the configured cap, then returns to its base interval as soon as its
checkpoint advances. The trade-off is that the first event after an idle
period can wait up to the cap before the worker notices it.

### Poison-event handling

By default an async projection that keeps failing on the same event exhausts its
retry budget and stops in the `Faulted` state, blocking all later events. Set
`AsyncOptions.OnPoisonEvent` to skip (dead-letter) the offending event and keep
the projection moving. Return `nil` to advance past the event; return an error to
stop the worker.

Field-encrypted events that can no longer be decrypted — a crypto-shredded key
(`mink.ErrKeyRevoked`), a tampered envelope (`mink.ErrDecryptionFailed`) — take the
same path. The async worker decrypts only the events the projection handles, one at a
time, so a decryption failure is attributed to *that* event rather than failing the
whole batch: it goes through `ErrorClassifier`, the retry budget and `OnPoisonEvent`
with the event **as stored** (ciphertext) and a `cause` satisfying
`errors.Is(cause, mink.ErrKeyRevoked)` / `mink.ErrDecryptionFailed`, while the events
before it in the batch are applied and checkpointed normally and undecryptable events
the projection does not handle are skipped without being decrypted. Return `nil` to
checkpoint past a shredded event. (`Rebuild` still fails on an undecryptable event.)

```go
engine.RegisterAsync(analyticsProjection, mink.AsyncOptions{
    BatchSize:   100,
    MaxRetries:  3,
    OnPoisonEvent: func(ctx context.Context, event mink.StoredEvent, cause error) error {
        // Record it for later inspection, then skip so the projection continues.
        log.Printf("dead-lettering poison event %s@%d: %v",
            event.Type, event.GlobalPosition, cause)
        deadLetter.Save(ctx, event, cause)
        return nil // returning a non-nil error would stop the worker instead
    },
})
```

### Transient vs. poison errors

By default every processing error counts against the same retry budget, so a brief
infrastructure blip (a dropped connection, a database failover) is indistinguishable
from a genuine *poison* event whose `Apply` fails deterministically — and a long-enough
outage can exhaust the budget and fault the projection over an event that was never
poison.

Set `AsyncOptions.ErrorClassifier` to retry transient infrastructure errors
**independently of the poison budget**. An error classified `ErrorClassTransient` is
retried with backoff but never consumes the budget, so it never reaches `OnPoisonEvent`
and never faults the worker; an `ErrorClassPoison` error is accounted exactly as before.
When the classifier is `nil` (the default) every error is poison — identical to prior
behavior, with zero overhead.

`DefaultErrorClassifier` is a batteries-included classifier: it treats an error as
transient when the error, or anything in its `Unwrap` chain, matches
`errors.Is(err, mink.ErrTransient)`, implements the exported `Retryable() bool` returning
`true`, or implements `interface{ Temporary() bool }` returning `true` (the `net.Error`
idiom). It deliberately does **not** treat `context.DeadlineExceeded` as transient, so a
genuinely hung poison event is not retried forever behind a batch timeout.

```go
engine.RegisterAsync(analyticsProjection, mink.AsyncOptions{
    MaxRetries:      3,                          // poison budget — poison errors only
    ErrorClassifier: mink.DefaultErrorClassifier, // transient errors retry off-budget
})
```

Mark your own infrastructure errors transient so the default classifier retries them
independently of the budget:

```go
func (p *AnalyticsProjection) Apply(ctx context.Context, e mink.StoredEvent) error {
    if err := p.db.ExecContext(ctx, /* ... */); err != nil {
        // A dropped connection is infrastructure, not a poison event — retry it without
        // spending the poison budget. errors.Is(returned, mink.ErrTransient) holds.
        return fmt.Errorf("write analytics row: %w", errors.Join(err, mink.ErrTransient))
    }
    return nil
}
```

To recognize your driver's transient error codes, wrap or compose `DefaultErrorClassifier`
in a custom classifier:

```go
ErrorClassifier: func(err error) mink.ErrorClass {
    var pgErr *pgconn.PgError
    if errors.As(err, &pgErr) && strings.HasPrefix(pgErr.Code, "08") { // connection exceptions
        return mink.ErrorClassTransient
    }
    return mink.DefaultErrorClassifier(err)
},
```

### Projection Status

Monitor projection health:

```go
// Get single projection status
status, err := engine.GetStatus("OrderSummary")
fmt.Printf("State: %s, Position: %d, Lag: %d\n",
    status.State, status.Position, status.Lag)

// Get all projection statuses
statuses := engine.GetAllStatuses()
for name, status := range statuses {
    fmt.Printf("%s: %s (error: %v)\n", name, status.State, status.LastError)
}
```

### Pausing, Resuming, and Rebuilding

Async and live projections can be paused and resumed at runtime without
stopping the whole engine — useful for maintenance or for taking a consistent
snapshot before a rebuild. `Rebuild` resets a single async projection's
checkpoint and replays the event log from the beginning, then resumes from the
rebuilt position. All three return `mink.ErrProjectionNotFound` for an unknown
name.

```go
// Temporarily stop an async/live projection (it stays registered and alive).
if err := engine.Pause("Analytics"); err != nil {
    log.Fatal(err)
}

// ... do maintenance, deploy a new read-model schema, etc. ...

// Resume processing from where it left off.
if err := engine.Resume("Analytics"); err != nil {
    log.Fatal(err)
}

// Replay the whole log into one projection. For a consistent rebuild the
// projection should be quiescent first (engine stopped, or projection paused).
if err := engine.Rebuild(ctx, "Analytics"); err != nil {
    log.Fatal(err)
}
```

### Fault supervision & self-healing

Without a restart policy a projection that exhausts its budget stops in `Faulted` and
its worker goroutine exits — recovery then needs a process restart or a manual `Rebuild`.
Set `AsyncOptions.RestartPolicy` to have the engine **restart a Faulted worker with
backoff, resuming strictly from its checkpoint** (never from position 0, even with
`StartFromBeginning`). `RestartForever` restarts without limit;
`ExponentialBackoffRestart(maxRestarts, base, max)` gives up after `maxRestarts` restarts
(a non-positive `maxRestarts` means unlimited) and then leaves the worker `Faulted`. A
persistent checkpoint-read failure faults but is itself restartable, so a checkpoint-store
outage that heals self-recovers. When `RestartPolicy` is `nil` (the default) a fault stays
terminal, exactly as before. A worker waiting to restart is reported in the new
`ProjectionStateRestarting` state, and the engine's graceful `Stop` still joins one parked
in restart backoff.

```go
engine.RegisterAsync(analyticsProjection, mink.AsyncOptions{
    ErrorClassifier: mink.DefaultErrorClassifier,
    // Restart a Faulted worker from its checkpoint, backing off 1s→1m, without limit.
    RestartPolicy:   mink.RestartForever(time.Second, time.Minute),
})
```

**Manual restart.** `Restart` relaunches a Faulted worker from its checkpoint on demand —
the operator counterpart to `RestartPolicy`, symmetric with `Pause`/`Resume`/`Rebuild`. It
is idempotent (a no-op on a worker that is not Faulted) and returns
`mink.ErrProjectionNotFound` for an unknown name.

```go
if err := engine.Restart(ctx, "Analytics"); err != nil {
    log.Fatal(err)
}
```

**Push-based fault alerting.** Register `WithProjectionStateObserver` to be *pushed* every
state transition instead of polling `GetStatus`. The callback receives the projection name,
the old and new state, and the fault error when a worker enters `Faulted`. It runs outside
the worker's state lock, so it may safely call back into the engine (e.g. `GetStatus`); keep
it non-blocking, since it runs on the worker's goroutine. With no observer registered there
is no callback and zero overhead.

```go
engine := mink.NewProjectionEngine(store,
    mink.WithCheckpointStore(checkpointStore),
    mink.WithProjectionStateObserver(func(name string, old, new mink.ProjectionState, err error) {
        if new == mink.ProjectionStateFaulted {
            alerting.Fire("projection faulted", "projection", name, "error", err)
        }
    }),
)
```

A supervised recovery is observable as
`Running → Faulted → Restarting → CatchingUp → Running`, so a self-heal is distinguishable
from a permanent fault.

## Read Model Repository

Generic repository for read model storage:

```go
// Interface definition
type ReadModelRepository[T any] interface {
    Get(ctx context.Context, id string) (*T, error)
    GetMany(ctx context.Context, ids []string) ([]*T, error)
    Find(ctx context.Context, query Query) ([]*T, error)
    FindOne(ctx context.Context, query Query) (*T, error)
    Count(ctx context.Context, query Query) (int64, error)
    Insert(ctx context.Context, model *T) error
    Update(ctx context.Context, id string, fn func(*T)) error
    Upsert(ctx context.Context, model *T) error
    Delete(ctx context.Context, id string) error
    DeleteMany(ctx context.Context, query Query) (int64, error)
    Clear(ctx context.Context) error
}

// Both the in-memory and PostgreSQL repositories also provide Exists(ctx, id)
// and GetAll(ctx) helpers beyond the interface above.

// In-memory implementation (great for testing)
repo := mink.NewInMemoryRepository[OrderSummary](func(o *OrderSummary) string {
    return o.OrderID  // ID extractor function
})

// CRUD operations
repo.Insert(ctx, &OrderSummary{OrderID: "order-1", Status: "Created"})

summary, err := repo.Get(ctx, "order-1")

repo.Update(ctx, "order-1", func(s *OrderSummary) {
    s.Status = "Shipped"
})

repo.Delete(ctx, "order-1")
```

### PostgreSQL Repository

For production use, go-mink provides a PostgreSQL-backed repository with **automatic schema migration**:

```go
import "go-mink.dev/adapters/postgres"

// Define your read model with mink struct tags
type OrderSummary struct {
    OrderID     string    `mink:"order_id,pk"`        // Primary key
    CustomerID  string    `mink:"customer_id,index"`  // Creates an index
    Status      string    `mink:"status"`
    ItemCount   int       `mink:"item_count"`
    TotalAmount float64   `mink:"total_amount"`
    CreatedAt   time.Time `mink:"created_at"`
    UpdatedAt   time.Time `mink:"updated_at"`
}

// Create repository with auto-migration
repo, err := postgres.NewPostgresRepository[OrderSummary](db,
    postgres.WithReadModelSchema("projections"),
    postgres.WithTableName("order_summaries"),
)
if err != nil {
    log.Fatal(err)
}

// Use exactly like in-memory repository
repo.Insert(ctx, &OrderSummary{
    OrderID:    "order-1",
    CustomerID: "cust-123",
    Status:     "pending",
})

// Queries work with full SQL support
query := mink.NewQuery().
    Where("status", mink.FilterOpEq, "pending").
    And("total_amount", mink.FilterOpGt, 100.0).
    OrderByDesc("created_at").
    WithLimit(10)

orders, err := repo.Find(ctx, query.Build())
```

#### Supported Struct Tags

| Tag | Description |
|-----|-------------|
| `mink:"column_name"` | Sets the column name (default: snake_case of field) |
| `mink:"-"` | Skip this field |
| `mink:"col,pk"` | Primary key |
| `mink:"col,index"` | Create index on column |
| `mink:"col,unique"` | Unique constraint (also creates index) |
| `mink:"col,nullable"` | Allow NULL values (see nullability note below) |
| `mink:"col,default=value"` | Default value (see security note below) |
| `mink:"col,type=VARCHAR(100)"` | Override SQL type (see security note below) |

> **Security Note**: The `default=` and `type=` values are validated against common SQL injection patterns but are interpolated into DDL statements. Only use static, hardcoded values in your source code. Never construct these tag values from user input or external sources.

> **Nullability Note**: `nullable` governs both the schema and reads. The column is emitted without `NOT NULL`, and a stored `NULL` in a nullable **non-pointer scalar** field (`string`, the `int`/`uint` kinds, `float32/64`, `bool`, `time.Time`) is read back as that field's Go zero value (`""`, `0`, `false`, zero time) — one `NULL` cell never aborts a `Find`/`Get`. Writes are unaffected: persisting a zero-value scalar stores that zero value, **not** `NULL`. To persist and read back a value distinguishable from the zero value, use a **pointer** field (`*string`, …), which reads `NULL` as `nil`. A `NULL` in a column that is *not* tagged `nullable` (e.g. an external write) surfaces a typed `*mink.NullColumnError` (matches `errors.Is(err, mink.ErrNullColumn)`) naming the column and field, instead of the driver's opaque `converting NULL to <type>` message. A non-`NULL` value that does not fit a nullable numeric field (e.g. a value beyond `int8`, or a negative value read into an unsigned field — reachable only via an out-of-band write) surfaces a typed `*mink.ColumnValueRangeError` (`errors.Is(err, mink.ErrColumnValueRange)`) rather than silently truncating; widen the field type to resolve it.

#### Go Type to SQL Mapping

| Go Type | PostgreSQL Type |
|---------|-----------------|
| `string` | `TEXT` |
| `int`, `int32` | `INTEGER` |
| `int64` | `BIGINT` |
| `float32` | `REAL` |
| `float64` | `DOUBLE PRECISION` |
| `bool` | `BOOLEAN` |
| `time.Time` | `TIMESTAMPTZ` |
| `[]byte` | `BYTEA` |
| `[]T` (slices) | `JSONB` |
| `map`, `struct` | `JSONB` |

> **Note on JSONB types**: While Go slices (other than `[]byte`), maps, and structs are mapped to `JSONB`, the current implementation stores them using Go's native database/sql handling. For complex JSONB data, use `[]byte` with manual JSON marshaling/unmarshaling, or implement custom `sql.Scanner` and `driver.Valuer` interfaces on your types.

> **Note on unsigned integers**: Go's unsigned integer types are mapped to PostgreSQL's signed integer types: `uint` and `uint32` are stored as `INTEGER` (max `2,147,483,647`), and `uint64` is stored as `BIGINT` (max `9,223,372,036,854,775,807`). Values greater than these limits will overflow or be rejected by PostgreSQL. If you need to store larger unsigned values, use an explicit tag such as `mink:"type=NUMERIC"` (or another appropriate type).

#### Transaction Support

Use transactions for consistent updates across multiple read models:

```go
tx, err := db.BeginTx(ctx, nil)
if err != nil {
    return err
}
defer tx.Rollback()

txRepo := repo.WithTx(tx)

// All operations in same transaction
txRepo.Insert(ctx, &OrderSummary{...})
txRepo.Update(ctx, "order-2", func(o *OrderSummary) {
    o.ItemCount++
})

return tx.Commit()
```

#### Schema Migration

The repository automatically:
- Creates the schema if it doesn't exist
- Creates the table with proper column types
- Adds indexes for `index` and `unique` tagged columns
- Adds missing columns when your struct evolves (non-breaking schema changes)

```go
// Disable auto-migration if you manage schema externally
repo, err := postgres.NewPostgresRepository[OrderSummary](db,
    postgres.WithReadModelSchema("projections"),
    postgres.WithAutoMigrate(false),
)

// Or run migration manually
err = repo.Migrate(ctx)
```

### Atomic conditional updates

Use `UpdateIf` when a projection shares a row with other writers. It checks the
current row and writes only the named fields in one operation. The in-memory
repository, PostgreSQL repository and its `WithTx` variant implement the optional
`mink.ConditionalUpdater` interface. Existing `ReadModelRepository[T]`
implementations can keep their current methods.

For example, an order projection can advance a nullable version and record the
first payment time. The table already exists and has a unique `order_id`. The
caller supplies a transaction, the observed version and the new event data.

```go
type OrderPayment struct {
    OrderID string     `mink:"order_id,pk"`
    Version *int64     `mink:"version,nullable"`
    PaidAt  *time.Time `mink:"paid_at,nullable"`
    IsPaid  bool       `mink:"is_paid"`
}

func applyPayment(ctx context.Context, db *sql.DB, tx *sql.Tx, id string,
    observed *int64, next int64, at time.Time, paid *bool) (bool, error) {
    repo, err := postgres.NewPostgresRepository[OrderPayment](db,
        postgres.WithTableName("order_payments"), postgres.WithAutoMigrate(false))
    if err != nil {
        return false, err
    }

    guard := mink.Filter{Field: "Version", Op: mink.FilterOpIsNull}
    if observed != nil {
        guard = mink.Filter{Field: "Version", Op: mink.FilterOpEq, Value: *observed}
    }
    changes := []mink.Assignment{
        mink.Set("Version", next),
        mink.SetIfNull("PaidAt", at),
    }
    if paid != nil {
        changes = append(changes, mink.Set("IsPaid", *paid))
    }
    applied, err := repo.WithTx(tx).UpdateIf(ctx, id, []mink.Filter{guard}, changes...)
    return applied, err
}
```

- **A successful write** returns `true, nil`, even if the stored values stay
  the same. In a transaction the write becomes durable when the caller commits.
- **A missing ID or failed guard** returns `false, nil`. PostgreSQL also reports
  zero affected rows if a [BEFORE UPDATE trigger suppresses the write](https://www.postgresql.org/docs/17/sql-update.html#SQL-UPDATE-OUTPUTS).
  The application decides whether to reload, retry or insert a missing row.
- **An error** preserves its cause for `errors.Is` and `errors.As`, including
  cancellation, constraint violations and serialization failures. The caller
  owns rollback and any retry of the entire transaction.

Supply at least one guard and one assignment. All guards must match. Use
`FilterOpEq` with a non-nil value or `FilterOpIsNull` without a value. Model
nullable scalars as pointers to distinguish SQL `NULL` from zero. An `int64`
version keeps its full precision.

Use the exact exported Go field name or its mapped column name (the `mink`
tag or default snake_case). For instance, `PaidAt` and `paid_at` name the same
field. Unknown fields, unsupported filters, incompatible values, key changes
and duplicate assignments return an error matching `mink.ErrInvalidQuery`.

`Set` writes explicit values, including `false`, `0`, `""` and `nil` for pointer
fields. Pass the field's Go type or the pointed-to value for a pointer field.
`SetIfNull` checks the stored value at write time. Use `Set("PaidAt", at)`
instead when a later event should replace an existing timestamp. Omitted
columns, including columns outside the model, stay untouched.

See [ADR-013](../adr/013-conditional-read-model-updates.md) for the adapter contract.

### Grouped conditions and bulk updates

Use `UpdateWhere` when an update to one ID needs alternatives or an ordered
comparison. For example, a projection that receives complete snapshots can
accept a newer version even if it missed an intermediate snapshot.

```go
func applySnapshot(ctx context.Context, repo mink.GuardedUpdater,
    id string, next int64, paid bool) (bool, error) {
    newer := mink.Or(
        mink.Where("Version", mink.FilterOpIsNull, nil),
        mink.Where("Version", mink.FilterOpLt, next),
    )
    return repo.UpdateWhere(ctx, id, newer,
        mink.Set("Version", next), mink.Set("IsPaid", paid))
}
```

The ID applies to every branch. Use an exact version check when each
intermediate event must be processed. `UpdateIf` keeps its existing equality
and null checks.

Use `UpdateMany` to apply the same assignments to all rows matching a
predicate. This example initializes the version on legacy, unpaid orders.

```go
func initializeVersions(ctx context.Context, repo mink.BulkUpdater) (int64, error) {
    legacy := mink.And(
        mink.Where("Version", mink.FilterOpIsNull, nil),
        mink.Where("IsPaid", mink.FilterOpEq, false),
    )
    return repo.UpdateMany(ctx, legacy, mink.Set("Version", int64(0)))
}
```

The count includes accepted writes that preserve the stored values. PostgreSQL
executes one parameterized `UPDATE`. A constraint failure rolls back the whole
statement. Memory stages all changes under one lock before publishing them.
Both methods support `WithTx(tx)` on PostgreSQL and use the same assignment
and field rules as `UpdateIf`.

Combine `mink.Where` conditions with `mink.And` and `mink.Or`. Empty groups,
missing assignments and invalid branches return `mink.ErrInvalidQuery`.
Use `FilterOpEq` and `FilterOpNe` for equality and inequality. Numeric, string
and time fields also support `FilterOpLt`, `FilterOpLte`, `FilterOpGt` and
`FilterOpGte`. String order follows the column collation in PostgreSQL and Go
string order in memory. Ordinary comparisons skip nulls. Pass `nil` with
`FilterOpIsNull` or `FilterOpIsNotNull` to test for nulls explicitly.

### Insert if absent

Use `mink.ConditionalInserter[T]` to seed a row without overwriting an existing
projection. The memory repository, PostgreSQL and its `WithTx` variant all
implement this capability.

```go
inserted, err := repo.InsertIfAbsent(ctx, &OrderPayment{OrderID: id})
```

A duplicate ID returns `false, nil` and leaves the existing row and caller's
transaction intact. PostgreSQL targets the configured unique key with
`ON CONFLICT`. A violation of another unique constraint on a new ID returns
the database error.

### Choosing a database operation

| Requirement | API and example | Memory | PostgreSQL |
|---|---|---|---|
| Patch from stored integers and return the row | [`UpdateReturning`, `Increment`, `Maximum`](../guide/computed-writes.md) | Yes | Yes |
| Insert or increment by composite key | [`UpsertReturning`](../guide/computed-writes.md#a-daily-counter-with-two-key-columns) | No | Yes |
| Compare stored and incoming rows or copy from a unique source | [`UpsertWhen`, `IncrementIf`, `FromKey`](../guide/conditional-upserts.md) | No | Yes |
| Lease eligible work and fence completion | [`Claim`, `ClaimJoined`, `CompleteClaim`](../guide/queue-claims.md) | No | Yes |
| Patch ordered batches with optional leases and composite keys | [`ClaimRows`, `UpdateKey`](../guide/ordered-claims.md) | No | Yes |
| Select fields across tables and remove duplicates | [`Select`, `Distinct`, `Exists`, `NotExists`](../guide/relational-queries.md) | No | Yes |
| Read optional relations, count groups and seek by two fields | [`LeftJoin`, `Count`, `CountBy`, `SelectBefore`](../guide/relational-counts.md) | No | Yes |
| Check related rows and update one target | [`UpdateJoined`, `Case`](../guide/relational-queries.md#decide-and-update-in-one-statement) | No | Yes |
| Replace a balance from a filtered ledger | [`UpsertSum`](../guide/aggregate-writes.md) | No | Yes |
| Apply, verify and journal schema changes together | [`ApplyMigrationBatch`](../guide/verified-migrations.md) | No | Yes |
| Inspect physical columns, constraints and unique keys | [`adapters.SchemaInspector`](../guide/schema-inspection.md) | No | Yes |

Use the optional interfaces or PostgreSQL-specific operations directly. There
is no automatic fallback to a sequence of reads and writes. With PostgreSQL
`WithTx(tx)`, the caller owns the transaction for read-model operations.
The verified migration runner owns its transaction and lock.

Use a [resumable backfill](../guide/backfills.md) to preview and checkpoint
row changes across batches. The [single-file CLI](../guide/cli.md#atomic-postgresql-migrations)
keeps its own migration history.

### Query Builder

Fluent query construction:

```go
// Build a query. NewQuery returns a *Query builder; pass query.Build() to the repo.
query := mink.NewQuery().
    Where("status", mink.FilterOpEq, "pending").
    And("total_amount", mink.FilterOpGt, 100.0).
    OrderByDesc("created_at").
    WithPagination(1, 10) // page 1, page size 10

// Execute query
orders, err := repo.Find(ctx, query.Build())

// Find single result
order, err := repo.FindOne(ctx, query.Build())

// Count matching records
count, err := repo.Count(ctx, query.Build())
```

### Filter Operators

```go
// Available filter operators (mink.FilterOp constants)
mink.FilterOpEq        // =  (equal)
mink.FilterOpNe        // != (not equal)
mink.FilterOpGt        // >  (greater than)
mink.FilterOpGte       // >= (greater than or equal)
mink.FilterOpLt        // <  (less than)
mink.FilterOpLte       // <= (less than or equal)
mink.FilterOpIn        // IN     (value is one of a list/slice)
mink.FilterOpNotIn     // NOT IN (value is not in a list/slice)
mink.FilterOpLike      // LIKE   (SQL pattern; caller supplies % / _ wildcards)
mink.FilterOpContains  // substring match on text, containment (@>) on JSONB
mink.FilterOpContainsIgnoreCase // case-insensitive literal substring on text
mink.FilterOpBetween   // BETWEEN (inclusive range; value is a 2-element slice)
mink.FilterOpIsNull    // IS NULL
mink.FilterOpIsNotNull // IS NOT NULL
```

Examples:

```go
// IN: status is one of the listed values (accepts []string, []int, etc.)
mink.NewQuery().Where("status", mink.FilterOpIn, []string{"pending", "shipped"})

// CONTAINS: substring match on a text column ('%' and '_' are escaped, not wildcards)
mink.NewQuery().Where("name", mink.FilterOpContains, "smith")

// CONTAINS: element/containment match on a JSONB column
mink.NewQuery().Where("tags", mink.FilterOpContains, "premium")

// BETWEEN: inclusive range
mink.NewQuery().Where("total_amount", mink.FilterOpBetween, []float64{50, 100})

// IS NULL / IS NOT NULL: the value is ignored
mink.NewQuery().Where("shipped_at", mink.FilterOpIsNull, nil)
```

> The PostgreSQL and in-memory repositories implement these query operators.

### Case-insensitive matching

Use `FilterOpContainsIgnoreCase` for a literal substring in a text field. For
example, the following matches `Maple Road` with the search `maple road`:

```go
mink.NewQuery().Where("name", mink.FilterOpContainsIgnoreCase, "maple road")
```

The operand must be a string. Characters such as `%`, `_`, and backslash are
literal. A null field never matches. PostgreSQL uses its active locale and the
in-memory repository uses Go's Unicode lowercase mapping. For identical matching
across databases and locales, normalize the stored text and search term with
the same function and use `FilterOpContains`.

See [ADR-012](../adr/012-case-insensitive-text-search.md) for the design decision.

## Subscription System

Subscribe to events for projections:

```go
// Event filters
typeFilter := mink.NewEventTypeFilter("OrderCreated", "OrderShipped")
categoryFilter := mink.NewCategoryFilter("Order")
compositeFilter := mink.NewCompositeFilter(typeFilter, categoryFilter)

// Subscription options
opts := mink.SubscriptionOptions{
    FromPosition: 0,                    // Start position
    Filter:       compositeFilter,      // Event filter
    BufferSize:   100,                  // Channel buffer
}

// Create subscription (requires SubscriptionAdapter)
sub, err := mink.NewCatchupSubscription(adapter, opts)
if err != nil {
    log.Fatal(err)
}

// Start receiving events
eventCh, err := sub.Subscribe(ctx)
if err != nil {
    log.Fatal(err)
}

for event := range eventCh {
    fmt.Printf("Received: %s at position %d\n", event.Type, event.GlobalPosition)
}
```

## Projection Rebuilding

Rebuild projections from the event log:

```go
// Create rebuilder
rebuilder := mink.NewProjectionRebuilder(store, checkpointStore)

// Create progress callback
progress := &mink.RebuildProgress{
    OnProgress: func(processed, total uint64) {
        pct := float64(processed) / float64(total) * 100
        fmt.Printf("Progress: %.1f%% (%d/%d)\n", pct, processed, total)
    },
    OnComplete: func() {
        fmt.Println("Rebuild complete!")
    },
    OnError: func(err error) {
        fmt.Printf("Error: %v\n", err)
    },
}

// Rebuild single projection
err := rebuilder.Rebuild(ctx, summaryProjection, mink.RebuildOptions{
    BatchSize: 1000,
    Progress:  progress,
})

// Rebuild all projections
err := rebuilder.RebuildAll(ctx, []mink.Projection{
    summaryProjection,
    analyticsProjection,
}, mink.RebuildOptions{BatchSize: 1000})
```

### Parallel Rebuilding

Rebuild multiple projections concurrently:

```go
parallelRebuilder := mink.NewParallelRebuilder(store, checkpointStore, 4) // 4 workers

err := parallelRebuilder.RebuildAll(ctx, []mink.Projection{
    summaryProjection,
    analyticsProjection,
    reportProjection,
}, mink.RebuildOptions{
    BatchSize: 1000,
})
```

### Clearable Projections

Projections that can be cleared before rebuild:

```go
type Clearable interface {
    Clear(ctx context.Context) error
}

// Implement on your projection
func (p *OrderSummaryProjection) Clear(ctx context.Context) error {
    return p.repo.Clear(ctx)
}

// Rebuilder automatically clears if projection implements Clearable
```

## Retry Policy

Configure how an async projection retries a failing event. `ExponentialBackoffRetry`
takes the retry budget first, then the backoff bounds:

```go
// ExponentialBackoffRetry(maxRetries, baseDelay, maxDelay)
retryPolicy := mink.ExponentialBackoffRetry(
    3,                     // max attempts before the event is treated as poison
    100*time.Millisecond,  // base delay
    5*time.Second,         // max delay (backoff is capped here)
)

engine.RegisterAsync(projection, mink.AsyncOptions{
    RetryPolicy: retryPolicy,
})
```

**One retry-count convention.** A **positive** budget means "that many attempts, then
stop"; a **non-positive** budget (`0` or negative) means **retry indefinitely**. The same
convention holds for `ExponentialBackoffRetry`, for the nil-policy `AsyncOptions.MaxRetries`
path, and for `RetryForever` — so the three can never disagree. When a `RetryPolicy` is set
it governs the budget and `MaxRetries` is ignored.

```go
mink.RetryForever(time.Second, time.Minute) // retry forever, with capped backoff
mink.NoRetry()                              // never retry — stop on the first error
```

Prefer `RetryForever` for unlimited retry and `NoRetry` for never; both read better than
relying on a `0` count.

:::warning Behavior change
`ExponentialBackoffRetry(0, …)` previously meant *never retry*; it now means *retry
forever*, matching the `MaxRetries` convention. If you passed a non-positive count to mean
"never," switch to `NoRetry()`.
:::

## Checkpoint Storage

Checkpoints track projection progress:

```go
// In-memory checkpoint store (for testing)
checkpointStore := memory.NewCheckpointStore()

// Get/Set checkpoints
pos, err := checkpointStore.GetCheckpoint(ctx, "OrderSummary")
err = checkpointStore.SetCheckpoint(ctx, "OrderSummary", 100)

// Get checkpoint with timestamp
pos, timestamp, err := checkpointStore.GetCheckpointWithTimestamp(ctx, "OrderSummary")

// List all checkpoints
checkpoints, err := checkpointStore.GetAllCheckpoints(ctx)
```

## Complete Example

See the [projections example](https://github.com/AshkanYarmoradi/go-mink/tree/main/examples/projections) for a complete working demonstration.

---

Next: [Adapters →](adapters)
