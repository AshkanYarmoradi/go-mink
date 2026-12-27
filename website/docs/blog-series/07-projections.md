---
id: projections
title: "Part 7: Projections and Read Models"
sidebar_position: 7
---

# Part 7: Projections and Read Models

Building optimized query views from your event stream.

---

*This is Part 7 of an 8-part series on Event Sourcing and CQRS with Go.*

---

## The Read Side Problem

Event sourcing stores events, not state. But users need fast queries. We build **read models**--denormalized views optimized for specific queries.

```
Events in Event Store
        │
        ▼
  ┌─────────────┐
  │  Projection │ ──────► Read Model (SQL, Redis, Elastic)
  └─────────────┘
```

---

## Projection Types

| Type | Consistency | Performance | Use Case |
|------|------------|-------------|----------|
| **Inline** | Explicit synchronous call | Adds caller latency | Counters, caches |
| **Async** | Eventual | High throughput | Read databases |
| **Live** | Transient | Best effort | Notifications |

---

## Inline Projections

The caller invokes `engine.ProcessInlineProjections(ctx, storedEvents)` explicitly. An append does not invoke projections or share a transaction with this call. Handle projection errors separately. This illustrative in-memory counter assumes each event is supplied once.

```go
type OrderCountProjection struct {
    mink.ProjectionBase
    count atomic.Int64 // sync/atomic
}

func (p *OrderCountProjection) Apply(ctx context.Context, event mink.StoredEvent) error {
    if event.Type == "OrderCreated" {
        p.count.Add(1)
    }
    return nil
}

func NewOrderCountProjection() *OrderCountProjection {
    return &OrderCountProjection{ProjectionBase: mink.NewProjectionBase("OrderCount", "OrderCreated")}
}
```

---

## Async Projections

Background workers read stored events in batches. This example assumes plain JSON, PostgreSQL and a unique `order_id`.

```go
type OrderListProjection struct {
    mink.ProjectionBase
    db *sql.DB
}

func (p *OrderListProjection) Apply(ctx context.Context, event mink.StoredEvent) error {
    switch event.Type {
    case "OrderCreated":
        var data OrderCreated
        if err := json.Unmarshal(event.Data, &data); err != nil {
            return err
        }
        _, err := p.db.ExecContext(ctx, `INSERT INTO order_list (order_id, customer_id)
            VALUES ($1, $2) ON CONFLICT (order_id) DO NOTHING`, data.OrderID, data.CustomerID)
        return err
    }
    return nil
}

func (p *OrderListProjection) ApplyBatch(ctx context.Context, events []mink.StoredEvent) error {
    for _, event := range events {
        if err := p.Apply(ctx, event); err != nil {
            return err
        }
    }
    return nil
}
```

---

## Live Projections

Call `engine.NotifyLiveProjections(ctx, storedEvents)` for transient updates. This example drops a notification if the subscriber is busy.

```go
type OrderNotificationProjection struct {
    mink.ProjectionBase
    broadcast chan<- OrderUpdate
}

func (p *OrderNotificationProjection) OnEvent(ctx context.Context, event mink.StoredEvent) {
    select {
    case p.broadcast <- OrderUpdate{OrderID: extractID(event.StreamID)}:
    default:
    }
}

func (p *OrderNotificationProjection) IsTransient() bool {
    return true
}
```

---

## The Projection Engine

```go
engine := mink.NewProjectionEngine(store,
    mink.WithCheckpointStore(checkpointStore),
)

orders := &OrderListProjection{
    ProjectionBase: mink.NewProjectionBase("OrderList", "OrderCreated"),
    db: db,
}
if err := engine.RegisterInline(NewOrderCountProjection()); err != nil {
    return err
}
if err := engine.RegisterAsync(orders, mink.AsyncOptions{
    BatchSize:    100,
    PollInterval: 100 * time.Millisecond,
}); err != nil {
    return err
}
if err := engine.RegisterLive(notificationProjection); err != nil {
    return err
}

if err := engine.Start(ctx); err != nil {
    return err
}
defer engine.Stop(ctx)
```

---

## Best Practices

### 1. Idempotent Projections

```go
// Use UPSERT instead of INSERT
p.db.Exec(`INSERT INTO order_list (order_id, status)
    VALUES ($1, $2)
    ON CONFLICT (order_id) DO UPDATE SET status = $2`,
    orderID, status)
```

### 2. Handle Unknown Events

```go
switch event.Type {
case "OrderCreated":
    // Handle
default:
    return nil  // Ignore, don't fail
}
```

### 3. Monitor Lag

```go
status, err := engine.GetStatus("OrderList")
if err != nil {
    return err
}
head, err := store.GetLastPosition(ctx)
if err != nil {
    return err
}
// Positions can have gaps. This distance is not an event count.
if head > status.LastPosition && head-status.LastPosition > 10000 {
    alerting.Warn("Projection position gap: %d", head-status.LastPosition)
}
```

---

## Key Takeaways

:::tip
1. **Projections build read models**: Transform events into queryable data
2. **Three types for different needs**: Inline, Async, Live
3. **Checkpoints enable restart**: Know where you left off
4. **Idempotency is crucial**: Events may be replayed
5. **Multiple read models are normal**: Different queries, different models
:::

---

[<-- Part 6: Middleware](/docs/blog-series/middleware) | [Part 8: Production -->](/docs/blog-series/production)
