---
title: Read Models
sidebar_position: 5
---

# Read Models & Projections

---

## Overview

A projection turns stored events into a view. Choose the delivery path by
how the application will recover when a handler fails.

| Mode | Who supplies events | Recovery |
| --- | --- | --- |
| Inline | Caller invokes `ProcessInlineProjections` synchronously | Handle the returned error and replay safely. |
| Async | Engine polls the adapter's global feed | Resume from a checkpoint and tolerate duplicate delivery. |
| Live | Caller invokes `NotifyLiveProjections` | Refresh the view after missed notifications. |

`EventStore.Append` and `SaveAggregate` do not dispatch inline or live
projections. Registering a projection does not make the event write and
read-model update atomic. A repository bound with `WithTx` shares only
the database transaction the caller actually passes to it.

## Projection Interfaces

### Base Projection Interface

All projections implement the base `Projection` interface:

```go
type Projection interface {
    // Name returns a unique identifier for this projection
    Name() string

    // HandledEvents returns the list of event types this projection handles
    HandledEvents() []string // Empty means all event types.
}
```

### 1. Inline Projections

Call the engine with the events to process. It waits for each applicable
handler and returns on the first failure. Earlier handlers may have written
data already. An error cannot undo a committed append. The following
example assumes ordered JSON events delivered once. For replay, make each
change idempotent, for example by checking the stream version on the row.

```go
type InlineProjection interface {
    Projection
    Apply(ctx context.Context, event StoredEvent) error
}

// Example: Order Summary projection using ProjectionBase
type OrderSummaryProjection struct {
    mink.ProjectionBase  // Embeds name and handled events
    repo mink.ReadModelRepository[OrderSummary]
}

func NewOrderSummaryProjection(repo mink.ReadModelRepository[OrderSummary]) *OrderSummaryProjection {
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

A worker polls for stored events, filters by type and invokes
`ApplyBatch`. Embedding `AsyncProjectionBase` supplies an `ApplyBatch`
that returns `mink.ErrNotImplemented`. The engine then calls `Apply` for
each matching event in order. Set the batch size in `AsyncOptions`.

```go
type AsyncProjection interface {
    Projection
    Apply(ctx context.Context, event StoredEvent) error
    ApplyBatch(ctx context.Context, events []StoredEvent) error
}

type AnalyticsProjection struct {
    mink.AsyncProjectionBase
    record func(context.Context, mink.StoredEvent) error
}

func NewAnalyticsProjection(record func(context.Context, mink.StoredEvent) error) *AnalyticsProjection {
    return &AnalyticsProjection{
        AsyncProjectionBase: mink.NewAsyncProjectionBase("Analytics", "OrderCreated"),
        record: record,
    }
}

func (p *AnalyticsProjection) Apply(ctx context.Context, event mink.StoredEvent) error {
    return p.record(ctx, event)
}
```

Use a durable, idempotent `record` function. For example, store one row per
event ID with `InsertIfAbsent` and derive totals from those rows. The
checkpoint is a separate write. A handler can succeed before a checkpoint
fails, or a later event in the batch can fail. The same events can then
be delivered again.

### 3. Live Projections

Live delivery is best effort. Only running workers receive new
notifications. A stopped or paused worker misses events and has no
automatic catch-up. A full buffer can block the caller until space is
available, the worker stops or the context is cancelled. Keep
`OnEvent` short and arrange a way to refresh the dashboard.

```go
type LiveProjection interface {
    Projection
    OnEvent(ctx context.Context, event StoredEvent)
    IsTransient() bool
}

type DashboardProjection struct {
    mink.LiveProjectionBase
    latest atomic.Uint64 // sync/atomic
}

func NewDashboardProjection() *DashboardProjection {
    return &DashboardProjection{
        LiveProjectionBase: mink.NewLiveProjectionBase("Dashboard", true,
            "OrderCreated", "OrderShipped"),
    }
}

func (p *DashboardProjection) OnEvent(ctx context.Context, event mink.StoredEvent) {
    p.latest.Store(event.GlobalPosition)
}
```

## Projection Engine

Register handlers before starting the engine. The example uses a memory
checkpoint store for one process. A production worker needs a durable
store across restarts. For async polling alone, `mink.WithCheckpointAdapter`
accepts the two-method `adapters.CheckpointAdapter`. Use a full
`mink.CheckpointStore` for rebuilds. When PostgreSQL stores the checkpoints,
complete the [checkpoint upgrade](event-store.md#upgrading-projection-checkpoints)
before starting workers. A failed pause read stops the poll before any events
are fetched.

```go
checkpointStore := memory.NewCheckpointStore()
engine := mink.NewProjectionEngine(store, mink.WithCheckpointStore(checkpointStore))

summaryProjection := NewOrderSummaryProjection(repo)
if err := engine.RegisterInline(summaryProjection); err != nil {
    return err
}
analyticsProjection := NewAnalyticsProjection(record)
opts := mink.DefaultAsyncOptions()
opts.PollInterval = time.Second
opts.RetryPolicy = mink.ExponentialBackoffRetry(3, 100*time.Millisecond, 5*time.Second)
if err := engine.RegisterAsync(analyticsProjection, opts); err != nil {
    return err
}
if err := engine.RegisterLive(NewDashboardProjection()); err != nil {
    return err
}
if err := engine.Start(ctx); err != nil {
    return err
}
// Keep the engine running for the service lifetime. Call engine.Stop
// with a fresh shutdown context and check its error on exit.
```

For each new batch the application owns, supply only those events.
Reloading an entire stream after each append would repeat earlier changes.

```go
if err := engine.ProcessInlineProjections(ctx, events); err != nil {
    return err
}
engine.NotifyLiveProjections(ctx, events)
```

An explicit `AsyncOptions` replaces the defaults. To change one setting,
start with `opts := mink.DefaultAsyncOptions()` and edit it before registration.
Async processing requires the adapter's global-position feed. Inline, async
and live handlers receive serialized `StoredEvent.Data`. The engine decrypts
handled events with the store's configured field encryption. It does not run
the full upcast and deserialize pipeline on their behalf.

:::note Panics in inline projections
A panic inside an inline projection's `Apply` is recovered by
`ProcessInlineProjections`, logged (projection, event type, stream, position, and the panic
value reduced to `mink.PanicValueSummary` — its type, plus the message only for a Go runtime
error), and returned as a `*ProjectionError` (`errors.Is(err, mink.ErrProjectionFailed)`)
that names the projection and event but never the payload — the same contract the async
and live paths have, which likewise log and wrap only the summary (visible for async
workers as `ProjectionStatus.Error`) — so the caller can handle the failure explicitly.
:::

### Idle polling

Async projections use a fixed polling interval by default. To reduce reads on
quiet feeds, pass `mink.WithAsyncIdleBackoff(time.Second)` to
`mink.NewProjectionEngine`. Each worker doubles its interval on an empty read
up to the configured cap, then returns to its base interval as soon as its
checkpoint advances. The trade-off is that the first event after an idle
period can wait up to the cap before the worker notices it.

### Poison-event handling

Without a poison handler, an exhausted retry budget faults the worker.
For per-event handling, return an error from `OnPoisonEvent` to stop, or
return nil after recording the failed event durably to continue.

:::warning Skipping after ApplyBatch
A failed `ApplyBatch` with multiple matching events identifies no individual
failed event. The worker retries or faults without invoking `OnPoisonEvent`.
Use an atomic or replay-safe batch handler. For per-event skipping, return
`mink.ErrNotImplemented` from `ApplyBatch` to use sequential `Apply`, or set
the batch size to one.
:::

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
        // A failed save must stop the worker. Protect sensitive stored data.
        return deadLetter.Save(ctx, event, cause)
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
When the classifier is `nil` (the default), every error is classified as poison.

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

Wrap a known transient cause with `errors.Join(err, mink.ErrTransient)`
only after classifying the failure. Treating every database error as
transient can leave a constraint violation retrying forever.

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
status, err := engine.GetStatus("Analytics")
if err != nil {
    return err
}
fmt.Printf("State: %s, position: %d\n", status.State, status.LastPosition)
for _, s := range engine.GetAllStatuses() {
    fmt.Printf("%s: %s (error: %s)\n", s.Name, s.State, s.Error)
}
```

`LastPosition` advances after the checkpoint write succeeds. A write failure
enters the worker's retry policy. During a retry the worker saves the pending
position before applying new events. A restart can replay uncheckpointed
work. A failed checkpoint after a poison skip faults the worker.
The engine does not populate `Lag` or `AverageLatency` here. Inline
registrations report a running state without processing counters.

### Pausing, Resuming, and Rebuilding

Use `Pause` and `Resume` for async or live registrations. Pausing an
async worker takes effect between batches. Wait separately for in-flight
work if maintenance requires a quiet database. A paused live worker can
still drain previously queued notifications. It drops new notifications.
Async workers also check `mink.ProjectionPauseReader` when their checkpoint
store implements it. This lets a PostgreSQL operator [pause polling through
the CLI](/docs/guide/cli). Local and stored pauses are independent.

`Rebuild` targets a registered async worker. It takes the worker's
processing lock, waits for an active batch and restores the previous
pause setting on success. A failed rebuild leaves the worker paused for
reconciliation. A checkpoint store lacking management operations returns
`mink.ErrNotImplemented` before rebuilding. Coordinate other processes separately.
All three operations report `mink.ErrProjectionNotFound` for unknown names.

```go
if err := engine.Pause("Analytics"); err != nil {
    return err
}
if err := engine.Rebuild(ctx, "Analytics"); err != nil {
    return err // Leave the worker paused for investigation.
}
return engine.Resume("Analytics")
```

### Fault supervision & self-healing

Without a restart policy a projection that exhausts its budget stops in `Faulted` and
its worker goroutine exits. Use `Restart` to relaunch it.
Set `AsyncOptions.RestartPolicy` to have the engine **restart a Faulted worker with
backoff, resuming from the stored checkpoint**. Restarts ignore
`StartFromBeginning`. With no checkpoint, replay can start at zero. `RestartForever` restarts without limit;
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
is no callback.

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

A projection owns the shape and meaning of its view. Code that needs
ordinary operations can depend on `mink.ReadModelRepository[T]`. Choose
the concrete repository when wiring the application. This interface is
independent of the event-store adapter. A backend can implement either
contract without implementing the other.

See [implementing a storage adapter](../guide/implementing-an-adapter.md) for backend responsibilities and shared tests.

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
```

Both bundled repositories also expose `Exists(ctx, id)` and
`GetAll(ctx)` on their concrete types. The in-memory implementation
lives in the root package.

```go
repo := mink.NewInMemoryRepository(func(o *OrderSummary) string {
    return o.OrderID
})
if err := repo.Insert(ctx, &OrderSummary{OrderID: "order-1", Status: "Created"}); err != nil {
    return err
}
summary, err := repo.Get(ctx, "order-1")
if err != nil {
    return err
}
fmt.Println(summary.Status)
```

`Get` and `FindOne` return `mink.ErrNotFound` for a miss. `GetMany`
skips missing IDs. Memory preserves the requested order and repeats.
PostgreSQL uses `IN`, so callers needing that behavior should index the
results by ID and reconstruct the requested sequence.

Use plain, copyable data structs with the memory repository. It takes a
snapshot on reads and writes, copying exported top-level pointers, maps
and slices one level deep. You can reuse a `[]byte` input after `Insert`.
For a `map[string][]byte` the map is separate but the byte slices are
shared. Keep deeper references, interface contents and private fields
immutable, or replace them with independently copied values.

`Update` edits a snapshot under the write lock. Do not call the repository
from the callback. A changed ID returns `mink.ErrInvalidQuery`. Use an ID
extractor that reads a stable identifier without mutating the model.

### PostgreSQL Repository

Pass a non-pointer struct as `T` and an application-owned `*sql.DB`.
The constructor migrates by default. Use `NewPostgresRepositoryContext`
to bound that work with a context.

```go
import "go-mink.dev/adapters/postgres"

// Define your read model with mink struct tags
type OrderSummary struct {
    OrderID     string     `mink:"order_id,pk"`        // Primary key
    CustomerID  string     `mink:"customer_id,index"`  // Creates an index
    Status      string     `mink:"status"`
    ItemCount   int        `mink:"item_count"`
    TotalAmount float64    `mink:"total_amount"`
    CreatedAt   time.Time  `mink:"created_at"`
    UpdatedAt   time.Time  `mink:"updated_at"`
    ShippedAt   *time.Time `mink:"shipped_at,nullable"`
}

// Create a repository with automatic migration.
repo, err := postgres.NewPostgresRepositoryContext[OrderSummary](ctx, db,
    postgres.WithReadModelSchema("projections"),
    postgres.WithTableName("order_summaries"),
)
if err != nil {
    return err
}
if err := repo.Insert(ctx, &OrderSummary{
    OrderID:    "order-1",
    CustomerID: "cust-123",
    Status:     "pending",
}); err != nil {
    return err
}
```

:::warning Single-key operations require a unique column
Explicitly tag the key with `pk` and enforce uniqueness in the database.
Without a tag, the constructor uses the configured ID field (default
`ID`). Applications relying on the old first-column fallback should add
a `pk` tag or configure `postgres.WithIDField("SKU")` with the Go field
name. If the key is missing or composite, `Get`, nonempty `GetMany`,
`Exists`, `Update`, `Upsert` and `Delete` return `mink.ErrInvalidQuery`
before execution. This also applies inside `WithTx`. The adapter trusts
your model declaration, so the underlying table must enforce uniqueness.
For composite keys use operations that take the whole key, such as
[`InsertIfAbsent`](#insert-if-absent), [`UpsertReturning`](../guide/computed-writes.md)
or [`UpdateKey`](../guide/ordered-claims.md).
:::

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

Use static `default=` and `type=` values. They are interpolated into
DDL after basic checks. Never derive them from external input.

For new tables, tag optional columns `nullable`, even when the Go field
is a pointer. A nullable scalar such as `int64` reads SQL NULL as its
zero value. Writing that zero stores a value. Use `*int64` to preserve
the distinction between nil and zero.

During ordinary model reads, unexpected NULLs that fail conversion into
required scalars can surface as `*mink.NullColumnError` (matching
`mink.ErrNullColumn`). An out-of-range value during conversion of a
nullable scalar can produce `*mink.ColumnValueRangeError` (matching
`mink.ErrColumnValueRange`). Check both the field and the stored data.

#### Go Type to SQL Mapping

| Go Type | PostgreSQL Type |
|---------|-----------------|
| `string` | `TEXT` |
| `int8`, `int16` | `SMALLINT` |
| `int`, `int32` | `INTEGER` |
| `int64` | `BIGINT` |
| `float32` | `REAL` |
| `float64` | `DOUBLE PRECISION` |
| `bool` | `BOOLEAN` |
| `time.Time` | `TIMESTAMPTZ` |
| `[]byte` | `BYTEA` |
| `[]T` (slices) | `JSONB` |
| `map`, `struct` | `JSONB` |

The constructor infers column types. It passes field values through
`database/sql`. For JSONB use a type implementing `sql.Scanner` and
`driver.Valuer`, or explicitly map a manually encoded field to JSONB
and test it with your driver. A plain `[]byte` field defaults to `BYTEA`.

Unsigned integers use the same signed SQL types as their signed
counterparts. Ensure all stored values fit both the Go and SQL types.
Type overrides require the tag's column slot, for example
`mink:"amount,type=NUMERIC"`. An override alone cannot expand the
range of a Go field or a driver's supported values.

#### Transaction Support

Bind repositories from the same pool to the caller's non-nil transaction.
Check each operation before committing. A PostgreSQL callback `Update`
reads a row and writes every mapped non-key field. A transaction by itself
does not protect this pattern from concurrent changes at Read Committed.
Use a guarded patch or acquire a [row lock](../guide/transactional-reads.md)
when other writers may change the row.

```go
tx, err := db.BeginTx(ctx, nil)
if err != nil {
    return err
}
defer tx.Rollback()

txRepo := repo.WithTx(tx)

if err := txRepo.Insert(ctx, &OrderSummary{OrderID: "order-1"}); err != nil {
    return err
}
applied, err := txRepo.UpdateIf(ctx, "order-2",
    []mink.Filter{{Field: "Status", Op: mink.FilterOpEq, Value: "pending"}},
    mink.Set("Status", "released"))
if err != nil {
    return err
}
if !applied {
    return errors.New("order-2 is missing or no longer pending")
}
return tx.Commit()
```

#### Schema Migration

Automatic migration creates a table with a declared primary key. Multiple
`pk` tags define one composite key. An absent key declaration or a missing
primary key column on an existing table requires an explicit correction.

The adapter adds all missing non-key columns in one `ALTER TABLE` using
the same nullability and declared defaults as on a fresh table. Adding a
required column to a populated table needs a default or an application
backfill. Earlier versions invented defaults based on SQL types. Check
schemas upgraded by those versions for unintended nullable columns.

Schema creation, column additions and index creation use separate statements.
A late failure can leave earlier changes in place. The repository does not
reconcile existing types, constraints or indexes. Use explicit
[verified migrations](../guide/verified-migrations.md) for controlled
changes and [schema inspection](../guide/schema-inspection.md) to check
the result.

```go
repo, err := postgres.NewPostgresRepository[OrderSummary](db,
    postgres.WithReadModelSchema("projections"),
    postgres.WithTableName("order_summaries"),
    postgres.WithAutoMigrate(false),
)
if err != nil {
    return err
}
// Only for an explicit run of the same additive migrator:
return repo.Migrate(ctx)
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
| Scan a view in batches and guard each change | [`mink.BackfillRepository[T]`](../guide/backfills.md) | Yes | Yes |
| Lock selected rows or inspect raw event evidence | [`SelectForUpdate`, `EvidenceQuery`](../guide/transactional-reads.md) | No | Yes |
| Insert selected fields or acquire advisory locks | [`InsertRows`, `AdvisoryLockTx`](../guide/transactional-writes.md) | No | Yes |
| Execute an application-owned SQL definition | [Native statements](../guide/native-statements.md) | No | Yes |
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

The base `mink.Query` combines filters with AND. Use a unique final
ordering field and nonnegative pagination. PostgreSQL does not supply an
implicit ordering. The memory repository sorts by ID by default and breaks
ties by ID. Both can ignore unknown sort fields. Validate user-selectable
sorts against a list the application controls.

```go
// Build a query. NewQuery returns a *Query builder; pass query.Build() to the repo.
query := mink.NewQuery().
    Where("status", mink.FilterOpEq, "pending").
    And("total_amount", mink.FilterOpGt, 100.0).
    OrderByDesc("created_at").
    OrderByAsc("order_id").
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

:::warning Delete scope
`Count` and `DeleteMany` use only the filters. An offset or limit does
not restrict a deletion. With no filters, `DeleteMany` clears the entire
view. `WithCount` sets a flag, but `Find` returns only rows. Request the
count separately and account for concurrent changes between statements.
:::

Both repositories reject unknown filter fields with
`mink.ErrUnknownFilterField`. Their basic queries have different rules.

| Behavior | In memory | PostgreSQL |
| --- | --- | --- |
| Field lookup | JSON tag or case-insensitive Go name, including promoted fields | Mapped column name or snake-case conversion of the supplied name |
| Numeric comparisons | Exact signed and unsigned integer comparisons. Mixed integer and float operands compare their represented values. | Uses database types and operators |
| Null comparisons | Go values, with explicit nil checks for null operators | SQL three-valued logic |
| `Contains` | String substring or slice membership | Literal text substring or JSONB containment |

For example, to use the same basic filter in both stores, give a field
matching `json:"order_id"` and `mink:"order_id,pk"` tags and filter by
`order_id`. Guarded updates resolve field names separately. For exact
counters pass an integer operand, since a value already rounded to a float
cannot recover the original digits. Memory sorts NaN above non-NaN and
treats two NaNs as equal. Test queries that change data on the deployment
database.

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

Use `SubscribeAll` with a global position to start a catch-up
subscription. The position is exclusive. A composite filter requires
all its filters to match. An adapter must supply a global feed.

```go
opts := mink.DefaultSubscriptionOptions()
opts.Filter = mink.NewCompositeFilter(
    mink.NewEventTypeFilter("OrderCreated", "OrderShipped"),
    mink.NewCategoryFilter("Order"),
)
sub, err := store.SubscribeAll(ctx, 0, opts)
if err != nil {
    return err
}
defer sub.Close()
for event := range sub.Events() {
    fmt.Printf("Received %s at position %d\n", event.Type, event.GlobalPosition)
}
return sub.Err()
```

## Projection Rebuilding

Use the standalone rebuilder while other writers to the view are stopped.
Before resetting progress or clearing the view, the rebuilder captures the
committed head. It processes events strictly after `FromPosition` through that
head, capped by `ToPosition` when set. Later appends belong to catch-up.
Gaps can make the estimated total larger than the event count.

A feed can temporarily withhold events while a transaction is open. An empty
page before the target returns `mink.ErrIncompleteRebuild`. The view may be
partial. Keep consumers paused, allow the gap to settle and rebuild again.
Resume from a saved position only when the view matches the checkpoint and
both reset options are disabled. Set the batch size on the rebuilder.

```go
rebuilder := mink.NewProjectionRebuilder(store, checkpointStore,
    mink.WithRebuilderBatchSize(1000))
opts := mink.DefaultRebuildOptions()
opts.ProgressCallback = func(p mink.RebuildProgress) {
    fmt.Printf("Processed %d events through %d\n", p.ProcessedEvents, p.CurrentPosition)
}
if err := rebuilder.RebuildInline(ctx, summaryProjection, opts); err != nil {
    return err
}
return rebuilder.RebuildAsync(ctx, analyticsProjection, opts)
```

### Parallel Rebuilding

Run independent async projections concurrently. Give each a distinct
checkpoint name and a separate target view.

```go
parallel := mink.NewParallelRebuilder(rebuilder, 4)
return parallel.RebuildAll(ctx, []mink.AsyncProjection{
    analyticsProjection, reportProjection,
}, opts)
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

```

`DefaultRebuildOptions()` enables checkpoint deletion and calls `Clear`
on projections implementing `Clearable`. A supplied options struct
replaces these defaults. For a partial replay into an existing view,
disable both options explicitly. The rebuild still writes checkpoints
as it processes batches. A failed checkpoint deletion stops the rebuild
before clearing the view. A failed checkpoint write also stops the
rebuild and can leave partial changes.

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

// The memory store provides timestamps as an extra method.
cp, err := checkpointStore.GetCheckpointWithTimestamp(ctx, "Analytics")
if err != nil {
    return err
}
if cp != nil {
    fmt.Println(cp.Position, cp.UpdatedAt)
}
```

The `mink.CheckpointStore` interface provides `GetCheckpoint`,
`SetCheckpoint`, `DeleteCheckpoint` and `GetAllCheckpoints`. A missing
checkpoint reads as position zero. Use durable storage for restarts
across processes. Registering a checkpoint store does not elect a single
writer across replicas.

## Complete Example

See the [projections example](https://github.com/AshkanYarmoradi/go-mink/tree/main/examples/projections) for a complete working demonstration.

---

Next: [Adapters →](adapters)
