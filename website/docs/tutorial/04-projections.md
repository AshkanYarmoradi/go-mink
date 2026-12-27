---
id: projections
title: "Part 4: Projections & Queries"
sidebar_position: 4
---

# Part 4: Projections & Queries

Build a searchable product catalog, an order history and a live dashboard.

## Overview

Use the `minkshop` module and the two event files for products and orders
from [Part 2](./02-domain-modeling.md). This chapter adds application
packages and a test. It uses the memory adapter so you can run the
example without a database. The application owns the product names,
status transitions and query rules.

## What are Projections?

A command changes an aggregate. A projection reads the resulting events
and builds a view shaped for a query. To answer “which products are
available?”, read the catalog instead of loading every product stream.

### Types of Projections

| Path | Example | Delivery |
| --- | --- | --- |
| Inline | Catalog and order history | The application passes new events to the engine and waits for each handler. |
| Async | Order activity | A worker polls the global feed and saves progress separately. |
| Live | Dashboard | The application sends best-effort notifications to running workers. |

An append commits independently. Registering an inline projection does
not attach it to the append transaction. If an update fails after a
successful append, repair or rebuild the view without running the
command again.

## Part 1: Define Read Models

The following two projections assume ordered JSON events delivered once
into fresh views. Repeating a stock change would apply the quantity twice.
Use [conditional updates](../core/read-models.md#atomic-conditional-updates)
with a stored version for replayable production writes. This example
keeps the original application's simplified price representation.

### Product Catalog Read Model

Create `internal/projections/product_catalog.go`:

```go
package projections

import (
	"context"
	"encoding/json"
	"time"

	"go-mink.dev"
	"minkshop/internal/domain/product"
)

// ProductView represents a product in the catalog.
type ProductView struct {
	ProductID      string    `json:"productId"`
	SKU            string    `json:"sku"`
	Name           string    `json:"name"`
	Description    string    `json:"description"`
	Price          float64   `json:"price"`
	AvailableStock int       `json:"availableStock"`
	ReservedStock  int       `json:"reservedStock"`
	IsAvailable    bool      `json:"isAvailable"`
	IsDiscontinued bool      `json:"isDiscontinued"`
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
}

// ProductCatalogProjection builds the product catalog read model.
type ProductCatalogProjection struct {
	mink.ProjectionBase
	repo mink.ReadModelRepository[ProductView]
}

// NewProductCatalogProjection creates a new projection.
func NewProductCatalogProjection(repo mink.ReadModelRepository[ProductView]) *ProductCatalogProjection {
	return &ProductCatalogProjection{
		ProjectionBase: mink.NewProjectionBase("ProductCatalog",
			"ProductCreated",
			"PriceChanged",
			"StockAdded",
			"StockReserved",
			"StockReleased",
			"StockShipped",
			"ProductDiscontinued",
		),
		repo: repo,
	}
}

// Apply processes an event and updates the read model.
func (p *ProductCatalogProjection) Apply(ctx context.Context, event mink.StoredEvent) error {
	switch event.Type {
	case "ProductCreated":
		var e product.ProductCreated
		if err := json.Unmarshal(event.Data, &e); err != nil {
			return err
		}
		return p.repo.Insert(ctx, &ProductView{
			ProductID:      e.ProductID,
			SKU:            e.SKU,
			Name:           e.Name,
			Description:    e.Description,
			Price:          e.Price,
			AvailableStock: e.InitialStock,
			IsAvailable:    e.InitialStock > 0,
			CreatedAt:      e.CreatedAt,
			UpdatedAt:      e.CreatedAt,
		})

	case "PriceChanged":
		var e product.PriceChanged
		if err := json.Unmarshal(event.Data, &e); err != nil {
			return err
		}
		return p.repo.Update(ctx, e.ProductID, func(v *ProductView) {
			v.Price = e.NewPrice
			v.UpdatedAt = e.ChangedAt
		})

	case "StockAdded":
		var e product.StockAdded
		if err := json.Unmarshal(event.Data, &e); err != nil {
			return err
		}
		return p.repo.Update(ctx, e.ProductID, func(v *ProductView) {
			v.AvailableStock += e.Quantity
			v.IsAvailable = !v.IsDiscontinued && v.AvailableStock > 0
			v.UpdatedAt = e.AddedAt
		})

	case "StockReserved":
		var e product.StockReserved
		if err := json.Unmarshal(event.Data, &e); err != nil {
			return err
		}
		return p.repo.Update(ctx, e.ProductID, func(v *ProductView) {
			v.AvailableStock -= e.Quantity
			v.ReservedStock += e.Quantity
			v.IsAvailable = !v.IsDiscontinued && v.AvailableStock > 0
			v.UpdatedAt = e.ReservedAt
		})

	case "StockReleased":
		var e product.StockReleased
		if err := json.Unmarshal(event.Data, &e); err != nil {
			return err
		}
		return p.repo.Update(ctx, e.ProductID, func(v *ProductView) {
			v.AvailableStock += e.Quantity
			v.ReservedStock -= e.Quantity
			v.IsAvailable = !v.IsDiscontinued && v.AvailableStock > 0
			v.UpdatedAt = e.ReleasedAt
		})

	case "StockShipped":
		var e product.StockShipped
		if err := json.Unmarshal(event.Data, &e); err != nil {
			return err
		}
		return p.repo.Update(ctx, e.ProductID, func(v *ProductView) {
			v.ReservedStock -= e.Quantity
			v.UpdatedAt = e.ShippedAt
		})

	case "ProductDiscontinued":
		var e product.ProductDiscontinued
		if err := json.Unmarshal(event.Data, &e); err != nil {
			return err
		}
		return p.repo.Update(ctx, e.ProductID, func(v *ProductView) {
			v.IsDiscontinued = true
			v.IsAvailable = false
			v.UpdatedAt = e.DiscontinuedAt
		})
	}

	return nil
}
```

### Order History Read Model

Create `internal/projections/order_history.go`:

```go
package projections

import (
	"context"
	"encoding/json"
	"time"

	"go-mink.dev"
	"minkshop/internal/domain/order"
)

// OrderView represents an order in the history.
type OrderView struct {
	OrderID        string             `json:"orderId"`
	CustomerID     string             `json:"customerId"`
	Status         string             `json:"status"`
	Items          []OrderItemView    `json:"items"`
	ItemCount      int                `json:"itemCount"`
	Subtotal       float64            `json:"subtotal"`
	ShippingCost   float64            `json:"shippingCost"`
	Tax            float64            `json:"tax"`
	TotalAmount    float64            `json:"totalAmount"`
	ShippingAddress AddressView       `json:"shippingAddress"`
	TrackingNumber string             `json:"trackingNumber,omitempty"`
	Carrier        string             `json:"carrier,omitempty"`
	PlacedAt       time.Time          `json:"placedAt"`
	PaidAt         *time.Time         `json:"paidAt,omitempty"`
	ShippedAt      *time.Time         `json:"shippedAt,omitempty"`
	DeliveredAt    *time.Time         `json:"deliveredAt,omitempty"`
	CancelledAt    *time.Time         `json:"cancelledAt,omitempty"`
	UpdatedAt      time.Time          `json:"updatedAt"`
}

// OrderItemView represents an item in an order view.
type OrderItemView struct {
	ProductID   string  `json:"productId"`
	ProductName string  `json:"productName"`
	Quantity    int     `json:"quantity"`
	UnitPrice   float64 `json:"unitPrice"`
	Subtotal    float64 `json:"subtotal"`
}

// AddressView represents a shipping address.
type AddressView struct {
	Name       string `json:"name"`
	Street     string `json:"street"`
	City       string `json:"city"`
	State      string `json:"state"`
	PostalCode string `json:"postalCode"`
	Country    string `json:"country"`
}

// OrderHistoryProjection builds the order history read model.
type OrderHistoryProjection struct {
	mink.ProjectionBase
	repo mink.ReadModelRepository[OrderView]
}

// NewOrderHistoryProjection creates a new projection.
func NewOrderHistoryProjection(repo mink.ReadModelRepository[OrderView]) *OrderHistoryProjection {
	return &OrderHistoryProjection{
		ProjectionBase: mink.NewProjectionBase("OrderHistory",
			"OrderPlaced",
			"PaymentReceived",
			"OrderConfirmed",
			"OrderShipped",
			"OrderDelivered",
			"OrderCancelled",
		),
		repo: repo,
	}
}

// Apply processes an event and updates the read model.
func (p *OrderHistoryProjection) Apply(ctx context.Context, event mink.StoredEvent) error {
	switch event.Type {
	case "OrderPlaced":
		var e order.OrderPlaced
		if err := json.Unmarshal(event.Data, &e); err != nil {
			return err
		}

		items := make([]OrderItemView, len(e.Items))
		itemCount := 0
		for i, item := range e.Items {
			items[i] = OrderItemView{
				ProductID:   item.ProductID,
				ProductName: item.ProductName,
				Quantity:    item.Quantity,
				UnitPrice:   item.UnitPrice,
				Subtotal:    item.Subtotal,
			}
			itemCount += item.Quantity
		}

		return p.repo.Insert(ctx, &OrderView{
			OrderID:      e.OrderID,
			CustomerID:   e.CustomerID,
			Status:       "pending",
			Items:        items,
			ItemCount:    itemCount,
			Subtotal:     e.Subtotal,
			ShippingCost: e.ShippingCost,
			Tax:          e.Tax,
			TotalAmount:  e.TotalAmount,
			ShippingAddress: AddressView{
				Name:       e.ShippingAddress.Name,
				Street:     e.ShippingAddress.Street,
				City:       e.ShippingAddress.City,
				State:      e.ShippingAddress.State,
				PostalCode: e.ShippingAddress.PostalCode,
				Country:    e.ShippingAddress.Country,
			},
			PlacedAt:  e.PlacedAt,
			UpdatedAt: e.PlacedAt,
		})

	case "PaymentReceived":
		var e order.PaymentReceived
		if err := json.Unmarshal(event.Data, &e); err != nil {
			return err
		}
		return p.repo.Update(ctx, e.OrderID, func(v *OrderView) {
			v.Status = "paid"
			v.PaidAt = &e.ReceivedAt
			v.UpdatedAt = e.ReceivedAt
		})

	case "OrderConfirmed":
		var e order.OrderConfirmed
		if err := json.Unmarshal(event.Data, &e); err != nil {
			return err
		}
		return p.repo.Update(ctx, e.OrderID, func(v *OrderView) {
			v.Status = "confirmed"
			v.UpdatedAt = e.ConfirmedAt
		})

	case "OrderShipped":
		var e order.OrderShipped
		if err := json.Unmarshal(event.Data, &e); err != nil {
			return err
		}
		return p.repo.Update(ctx, e.OrderID, func(v *OrderView) {
			v.Status = "shipped"
			v.TrackingNumber = e.TrackingNumber
			v.Carrier = e.Carrier
			v.ShippedAt = &e.ShippedAt
			v.UpdatedAt = e.ShippedAt
		})

	case "OrderDelivered":
		var e order.OrderDelivered
		if err := json.Unmarshal(event.Data, &e); err != nil {
			return err
		}
		return p.repo.Update(ctx, e.OrderID, func(v *OrderView) {
			v.Status = "delivered"
			v.DeliveredAt = &e.DeliveredAt
			v.UpdatedAt = e.DeliveredAt
		})

	case "OrderCancelled":
		var e order.OrderCancelled
		if err := json.Unmarshal(event.Data, &e); err != nil {
			return err
		}
		return p.repo.Update(ctx, e.OrderID, func(v *OrderView) {
			v.Status = "cancelled"
			v.CancelledAt = &e.CancelledAt
			v.UpdatedAt = e.CancelledAt
		})
	}

	return nil
}
```

### Sales Dashboard (Live Projection)

Add `internal/projections/dashboard.go`. The dashboard displays the count
of order notifications this process has received. A restart resets the
count, and a user refreshing the dashboard can query the order view.

```go
package projections

import (
    "context"
    "sync/atomic"

    "go-mink.dev"
)

// DashboardProjection counts delivered order notifications.
type DashboardProjection struct {
    mink.LiveProjectionBase
    seen atomic.Uint64
}

// NewDashboardProjection subscribes the dashboard to placed orders.
func NewDashboardProjection() *DashboardProjection {
    return &DashboardProjection{
        LiveProjectionBase: mink.NewLiveProjectionBase("Dashboard", true, "OrderPlaced"),
    }
}

// OnEvent receives events after the engine filters by type.
func (p *DashboardProjection) OnEvent(context.Context, mink.StoredEvent) {
    p.seen.Add(1)
}

// Seen returns the number of notifications received in this process.
func (p *DashboardProjection) Seen() uint64 { return p.seen.Load() }
```

### Order activity (Async Projection)

Add `internal/projections/activity.go`. Use a unique event ID so a retry
after a failed checkpoint can safely deliver the same event again.
Embedding `AsyncProjectionBase` tells the worker to fall back to
`Apply` for each event unless we supply our own `ApplyBatch`.

```go
package projections

import (
    "context"

    "go-mink.dev"
)

// Activity records a placed order by event ID.
type Activity struct {
    ID string
    StreamID string
}

// OrderActivity records each order placement once.
type OrderActivity struct {
    mink.AsyncProjectionBase
    Rows mink.ConditionalInserter[Activity]
}

// Apply ignores duplicate event IDs and reports write errors.
func (p *OrderActivity) Apply(ctx context.Context, event mink.StoredEvent) error {
    _, err := p.Rows.InsertIfAbsent(ctx, &Activity{ID: event.ID, StreamID: event.StreamID})
    return err
}
```

## Part 2: Set Up Projection Engine

Add `internal/views/views.go`. Keep the memory repositories and their
checkpoints together. Restarting with an old checkpoint and empty views
would skip earlier events. In an existing application, pass the event
store already used by the command handlers. The caller owns its lifetime.

```go
package views

import (
    "context"
    "fmt"

    "go-mink.dev"
    "go-mink.dev/adapters/memory"
    "minkshop/internal/projections"
)

// ReadSide groups this application's projections and queries.
type ReadSide struct {
    Engine *mink.ProjectionEngine
    ProductRepo mink.ReadModelRepository[projections.ProductView]
    OrderRepo mink.ReadModelRepository[projections.OrderView]
    Dashboard *projections.DashboardProjection
    Activity mink.ReadModelRepository[projections.Activity]
}

// Start creates fresh views for this process.
func Start(ctx context.Context, store *mink.EventStore) (*ReadSide, error) {
    products := mink.NewInMemoryRepository(func(p *projections.ProductView) string { return p.ProductID })
    orders := mink.NewInMemoryRepository(func(o *projections.OrderView) string { return o.OrderID })
    activity := mink.NewInMemoryRepository(func(a *projections.Activity) string { return a.ID })
    dashboard := projections.NewDashboardProjection()
    engine := mink.NewProjectionEngine(store, mink.WithCheckpointStore(memory.NewCheckpointStore()))

    if err := engine.RegisterInline(projections.NewProductCatalogProjection(products)); err != nil {
        return nil, err
    }
    if err := engine.RegisterInline(projections.NewOrderHistoryProjection(orders)); err != nil {
        return nil, err
    }
    if err := engine.RegisterAsync(&projections.OrderActivity{
        AsyncProjectionBase: mink.NewAsyncProjectionBase("OrderActivity", "OrderPlaced"),
        Rows: activity,
    }); err != nil {
        return nil, err
    }
    if err := engine.RegisterLive(dashboard); err != nil {
        return nil, err
    }
    if err := engine.Start(ctx); err != nil {
        return nil, err
    }
    return &ReadSide{
        Engine: engine, ProductRepo: products, OrderRepo: orders,
        Dashboard: dashboard, Activity: activity,
    }, nil
}
```

The `fmt` import is used by the method in Part 5. Stop the engine before
closing the event store. For an existing stream history, rebuild the
inline views before accepting new writes. See
[projection rebuilding](../core/read-models.md#projection-rebuilding).

## Part 3: Create Query Services

Add `internal/queries/queries.go`. `NewQuery` returns a builder.
`Find` accepts its built `mink.Query`. End each sort with a unique ID to
break ties. Bound the page size at the application boundary.

```go
package queries

import (
    "context"
    "fmt"

    "go-mink.dev"
    "minkshop/internal/projections"
)

// AvailableProducts finds matching catalog entries in a stable order.
func AvailableProducts(ctx context.Context, repo mink.ReadModelRepository[projections.ProductView],
    term string, limit int) ([]*projections.ProductView, error) {
    if limit < 1 || limit > 100 {
        return nil, fmt.Errorf("limit must be between 1 and 100")
    }
    q := mink.NewQuery().
        Where("IsAvailable", mink.FilterOpEq, true).
        And("Name", mink.FilterOpContainsIgnoreCase, term).
        OrderByAsc("Name").OrderByAsc("ProductID").
        WithLimit(limit)
    return repo.Find(ctx, q.Build())
}

// CustomerOrders reads one page for an authorized customer.
func CustomerOrders(ctx context.Context, repo mink.ReadModelRepository[projections.OrderView],
    customerID string, page int) ([]*projections.OrderView, error) {
    if customerID == "" || page < 1 || page > 10000 {
        return nil, fmt.Errorf("invalid customer or page")
    }
    q := mink.NewQuery().
        Where("CustomerID", mink.FilterOpEq, customerID).
        OrderByDesc("PlacedAt").OrderByAsc("OrderID").
        WithPagination(page, 25)
    return repo.Find(ctx, q.Build())
}
```

These queries use Go names with the in-memory repository. When changing
storage, verify [field mapping and comparisons](../core/read-models.md#filter-operators)
and handle nested values such as line items explicitly. Recheck access
when serving a page. A customer ID from an incoming request does not
establish permission to view those orders.

## Part 4: Update Demo with Queries

Exercise the application code in `internal/views/views_test.go`. Use a
fresh store, project a product and an order, then query both views.
The test uses the same explicit delivery method as a command handler
after a successful save. Add that method in Part 5 before running it.

```go
package views_test

import (
    "context"
    "testing"
    "time"

    "go-mink.dev"
    "go-mink.dev/adapters/memory"
    "minkshop/internal/domain/order"
    "minkshop/internal/domain/product"
    "minkshop/internal/queries"
    "minkshop/internal/views"
)

func TestReadSide(t *testing.T) {
    ctx := t.Context()
    store := mink.New(memory.NewAdapter())
    t.Cleanup(func() {
        if err := store.Close(); err != nil {
            t.Error(err)
        }
    })
    if err := store.Initialize(ctx); err != nil {
        t.Fatal(err)
    }
    store.RegisterEvents(product.AllEvents()...)
    store.RegisterEvents(order.AllEvents()...)
    side, err := views.Start(ctx, store)
    if err != nil {
        t.Fatal(err)
    }
    defer func() {
        shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
        defer cancel()
        if err := side.Engine.Stop(shutdown); err != nil {
            t.Error(err)
        }
    }()

    appendFirst := func(stream string, event any) {
        t.Helper()
        if err := store.Append(ctx, stream, []any{event}, mink.ExpectVersion(mink.NoStream)); err != nil {
            t.Fatal(err)
        }
        if err := side.Deliver(ctx, store, stream, 0, 1); err != nil {
            t.Fatal(err)
        }
    }
    appendFirst("Product-p1", product.ProductCreated{
        ProductID: "p1", Name: "Table lamp", InitialStock: 2,
    })
    appendFirst("Order-o1", order.OrderPlaced{OrderID: "o1", CustomerID: "c1"})

    products, err := queries.AvailableProducts(ctx, side.ProductRepo, "LAMP", 10)
    if err != nil || len(products) != 1 || products[0].ProductID != "p1" {
        t.Fatalf("product lookup returned %d rows, error %v", len(products), err)
    }
    orders, err := queries.CustomerOrders(ctx, side.OrderRepo, "c1", 1)
    if err != nil || len(orders) != 1 || orders[0].OrderID != "o1" {
        t.Fatalf("order lookup returned %d rows, error %v", len(orders), err)
    }

    wait, cancel := context.WithTimeout(ctx, 5*time.Second)
    defer cancel()
    ticks := time.NewTicker(10*time.Millisecond)
    defer ticks.Stop()
    for {
        n, err := side.Activity.Count(wait, mink.Query{})
        if err != nil {
            t.Fatal(err)
        }
        if n == 1 {
            break
        }
        select {
        case <-wait.Done():
            t.Fatal("order activity did not catch up")
        case <-ticks.C:
        }
    }
}
```

The test waits for a specific observable change in the async view. It
does not assume the live worker has already delivered a notification.

## Part 5: Process Projections

Add this method to `internal/views/views.go`. The tutorial uses one
writer and delivers each successful append once. `LoadRaw` starts
strictly after the given stream version. Restrict the result to the
versions written by this command so a later append cannot accidentally
be delivered by the earlier command.

```go
// Deliver applies one known range of committed stream versions.
func (v *ReadSide) Deliver(ctx context.Context, store *mink.EventStore,
    stream string, before, through int64) error {
    if before < 0 || through <= before {
        return fmt.Errorf("invalid stream version range")
    }
    rows, err := store.LoadRaw(ctx, stream, before)
    if err != nil {
        return err
    }
    count := through - before
    if int64(len(rows)) < count {
        return fmt.Errorf("missing stored events through version %d", through)
    }
    batch := rows[:count]
    for i, event := range batch {
        if event.Version != before+int64(i)+1 {
            return fmt.Errorf("unexpected stream version %d", event.Version)
        }
    }
    if err := v.Engine.ProcessInlineProjections(ctx, batch); err != nil {
        return err
    }
    v.Engine.NotifyLiveProjections(ctx, batch)
    return nil
}
```

Run the test from the application module.

```bash
go test -count=1 -run '^TestReadSide$' ./internal/views
```

### Integrating with command handlers

The tutorial aggregates embed `mink.AggregateBase`, which implements
`mink.VersionSetter`. Capture `agg.Version()` before `SaveAggregate`.
When the save succeeds
and the version advances, pass the old and new versions to `Deliver`
with the aggregate stream ID. If the save writes no events, skip delivery.
Store any application-specific delivery failure separately from the
command outcome. The event log already contains the change.

This demonstration leaves a crash window between persistence and
delivery. For a durable projection, prefer an idempotent async handler
and persistent checkpoints. Reconcile or rebuild after a failure.
Keep external effects out of the replay path.

## What's Next?

Continue to [Part 5: Testing](./05-testing.md) to test individual handlers
and aggregate behavior.

## Key Takeaways

- Projections choose their own storage independently of the event log.
- Inline and live handlers require explicit delivery. Only the async
  worker polls the global feed.
- Idempotent writes allow an async worker to replay events after a
  failed checkpoint.
- Use `Find(ctx, query.Build())` for lists, `Get` for one ID and
  `Count` for the total matching the filters.
