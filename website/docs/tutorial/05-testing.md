---
id: testing
title: "Part 5: Testing"
sidebar_position: 5
---

# Part 5: Testing

Test your event-sourced application with confidence.



---

## Overview

In this part, you'll:

- Write BDD-style aggregate tests
- Test projections with fixtures
- Use event assertions
- Add integration tests with containers

**Time**: ~35 minutes

---

## Why Testing Event Sourcing is Different

Event-sourced systems are actually **easier** to test because:

1. **Deterministic**: Given the same events, you always get the same state
2. **Observable**: Every state change produces a visible event
3. **Time-travel**: You can replay any historical scenario

```
Traditional Testing:         Event Sourcing Testing:
─────────────────────────────────────────────────────────
Setup DB state               Given these events happened
Call method                  When I do this action
Assert DB state changed      Then these events are produced
```

---

## Part 1: BDD-Style Aggregate Tests

The `testing/bdd` package provides a fluent API for testing aggregates.

Create `internal/domain/product/product_test.go`:

```go
package product_test

import (
	"testing"

	"go-mink.dev/testing/bdd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"minkshop/internal/domain/product"
)

func TestProduct_Create(t *testing.T) {
    for _, tc := range []struct {
        name, sku string
        price float64
        stock int
        want error
    }{
        {"empty SKU", "", 10, 5, product.ErrInvalidSKU},
        {"zero price", "SKU-1", 0, 5, product.ErrInvalidPrice},
        {"negative stock", "SKU-1", 10, -1, product.ErrInvalidQuantity},
    } {
        t.Run(tc.name, func(t *testing.T) {
            p := product.NewProduct("PROD-001")
            bdd.Given(t, p).When(func() error {
                return p.Create(tc.sku, "Widget", "Example", tc.price, tc.stock)
            }).ThenError(tc.want)
            require.Empty(t, p.UncommittedEvents())
        })
    }
}

func TestProduct_ReserveStock(t *testing.T) {
    created := product.ProductCreated{ProductID: "PROD-001", InitialStock: 5}
    p := product.NewProduct(created.ProductID)
    bdd.Given(t, p, created).When(func() error {
        return p.ReserveStock("ORDER-001", 6)
    }).ThenError(product.ErrInsufficientStock)

    require.NoError(t, p.ReserveStock("ORDER-001", 3))
    require.Len(t, p.UncommittedEvents(), 1)
    reserved, ok := p.UncommittedEvents()[0].(product.StockReserved)
    require.True(t, ok)
    assert.Equal(t, "ORDER-001", reserved.OrderID)
    assert.Equal(t, 3, reserved.Quantity)
    assert.False(t, reserved.ReservedAt.IsZero())
    assert.Equal(t, 2, p.AvailableStock)

    replayed := product.NewProduct(created.ProductID)
    require.NoError(t, replayed.ApplyEvent(created))
    require.NoError(t, replayed.ApplyEvent(reserved))
    require.Empty(t, replayed.UncommittedEvents())
    require.Equal(t, p.AvailableStock, replayed.AvailableStock)
    require.NoError(t, replayed.ReleaseStock("ORDER-001", "cancelled"))
    assert.Equal(t, 5, replayed.AvailableStock)
}
```

`Given` applies history when `When` runs. The product in Part 2 advances its
version in `ApplyEvent`. Clearing pending events alone would leave a newly
created product at version zero. For clock-generated values check the
meaningful fields and timestamp separately.

### Order tests

Create `internal/domain/order/order_test.go`:

```go
package order_test

import (
    "testing"

    "github.com/stretchr/testify/require"
    "go-mink.dev/testing/bdd"
    "minkshop/internal/domain/order"
)

func TestOrder_Place(t *testing.T) {
    address := order.ShippingAddress{Street: "Example Street", City: "Delft"}
    items := []order.OrderLineItem{{
        ProductID: "PROD-001", Quantity: 2, UnitPrice: 10, Subtotal: 20,
    }}
    o := order.NewOrder("ORDER-001")
    bdd.Given(t, o).When(func() error {
        return o.Place("C1", "CART1", nil, address, 3, 0.1)
    }).ThenError(order.ErrEmptyOrder)
    require.NoError(t, o.Place("C1", "CART1", items, address, 3, 0.1))
    require.Len(t, o.UncommittedEvents(), 1)
    placed, ok := o.UncommittedEvents()[0].(order.OrderPlaced)
    require.True(t, ok)
    require.Equal(t, 25.0, placed.TotalAmount)
    require.False(t, placed.PlacedAt.IsZero())
}

func TestOrder_Ship(t *testing.T) {
    placed := order.OrderPlaced{OrderID: "ORDER-001", TotalAmount: 25}
    o := order.NewOrder(placed.OrderID)
    bdd.Given(t, o, placed).When(func() error {
        return o.Ship("TRACK-1", "carrier")
    }).ThenError(order.ErrOrderNotConfirmed)
    require.Empty(t, o.UncommittedEvents())

    require.NoError(t, o.ReceivePayment("PAY-1", 25, "card"))
    require.NoError(t, o.Confirm())
    require.NoError(t, o.Ship("TRACK-1", "carrier"))
    require.ErrorIs(t, o.Cancel("late", "C1"), order.ErrOrderAlreadyShipped)
    require.Equal(t, order.StatusShipped, o.Status)
}
```

## Part 2: Testing Projections

Test one handler by passing the same repository to the projection
constructor and the fixture. The fixture serializes domain event values
as JSON, assigns stream versions and calls `Apply` directly. It does not
exercise worker scheduling, retries or checkpoint persistence.

Create `internal/projections/product_catalog_test.go` in the
[Part 4 application](./04-projections.md).

```go
package projections_test

import (
    "testing"

    "github.com/stretchr/testify/require"
    "go-mink.dev"
    fixtures "go-mink.dev/testing/projections"
    "minkshop/internal/domain/product"
    "minkshop/internal/projections"
)

func TestProductCatalogProjection(t *testing.T) {
    repo := mink.NewInMemoryRepository(func(p *projections.ProductView) string {
        return p.ProductID
    })
    catalog := projections.NewProductCatalogProjection(repo)
    test := fixtures.TestInlineProjection[projections.ProductView](t, catalog).
        WithRepository(repo)

    test.GivenDomainEvents("Product-p1",
        product.ProductCreated{ProductID: "p1", Name: "Table lamp", InitialStock: 2},
        product.StockReserved{ProductID: "p1", OrderID: "o1", Quantity: 2},
    )
    test.ThenReadModelCount(1)
    view, err := repo.Get(t.Context(), "p1")
    require.NoError(t, err)
    require.Zero(t, view.AvailableStock)
    require.Equal(t, 2, view.ReservedStock)
    require.False(t, view.IsAvailable)

    test.GivenDomainEvents("Product-p1",
        product.StockReleased{ProductID: "p1", OrderID: "o1", Quantity: 2},
    )
    view, err = repo.Get(t.Context(), "p1")
    require.NoError(t, err)
    require.Equal(t, 2, view.AvailableStock)
    require.Zero(t, view.ReservedStock)
    require.True(t, view.IsAvailable)
}

func TestOrderActivityReplay(t *testing.T) {
    rows := mink.NewInMemoryRepository(func(a *projections.Activity) string { return a.ID })
    activity := &projections.OrderActivity{
        AsyncProjectionBase: mink.NewAsyncProjectionBase("OrderActivity", "OrderPlaced"),
        Rows: rows,
    }
    event := mink.StoredEvent{ID: "evt-1", StreamID: "Order-o1", Type: "OrderPlaced"}
    require.NoError(t, activity.Apply(t.Context(), event))
    require.NoError(t, activity.Apply(t.Context(), event))
    require.Equal(t, 1, rows.Len())
}
```

Exercise the delivery boundary separately. The following test imports
`minkshop/internal/views` and verifies that a later append cannot change
the result for an earlier range. Add it as
`internal/views/delivery_test.go`.

```go
package views_test

import (
    "context"
    "testing"
    "time"

    "github.com/stretchr/testify/require"
    "go-mink.dev"
    "go-mink.dev/adapters/memory"
    "minkshop/internal/domain/product"
    "minkshop/internal/views"
)

func TestDeliverVersionRange(t *testing.T) {
    ctx := t.Context()
    store := mink.New(memory.NewAdapter())
    t.Cleanup(func() { require.NoError(t, store.Close()) })
    require.NoError(t, store.Initialize(ctx))
    store.RegisterEvents(product.AllEvents()...)
    side, err := views.Start(ctx, store)
    require.NoError(t, err)
    t.Cleanup(func() {
        shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
        defer cancel()
        require.NoError(t, side.Engine.Stop(shutdown))
    })

    const stream = "Product-p1"
    require.NoError(t, store.Append(ctx, stream, []any{
        product.ProductCreated{ProductID: "p1", InitialStock: 2},
    }, mink.ExpectVersion(mink.NoStream)))
    require.NoError(t, store.Append(ctx, stream, []any{
        product.StockReserved{ProductID: "p1", OrderID: "o1", Quantity: 1},
    }, mink.ExpectVersion(1)))

    require.NoError(t, side.Deliver(ctx, store, stream, 0, 1))
    first, err := side.ProductRepo.Get(ctx, "p1")
    require.NoError(t, err)
    require.Equal(t, 2, first.AvailableStock)

    require.NoError(t, side.Deliver(ctx, store, stream, 1, 2))
    next, err := side.ProductRepo.Get(ctx, "p1")
    require.NoError(t, err)
    require.Equal(t, 1, next.AvailableStock)
}
```

Run `go test -count=1 ./internal/projections ./internal/views`. The
`TestReadSide` integration test from Part 4 also starts the async worker
and waits for the activity row with a deadline.

---

## Part 3: Event Assertions

Use the `testing/assertions` package for detailed event matching.

Create `internal/domain/product/assertions_test.go`:

```go
package product_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go-mink.dev/testing/assertions"
	"minkshop/internal/domain/product"
)

func TestProductEvents_WithAssertions(t *testing.T) {
	t.Run("event fields match exactly", func(t *testing.T) {
		p := product.NewProduct("PROD-001")
		_ = p.Create("SKU-001", "Widget", "Description", 99.99, 50)

		events := p.UncommittedEvents()

		assertions.AssertEventTypes(t, events, "ProductCreated")
		assertions.AssertEventCount(t, events, 1)
		
		require.Len(t, events, 1)
		created, ok := events[0].(product.ProductCreated)
		require.True(t, ok)
		require.Equal(t, "PROD-001", created.ProductID)
		require.Equal(t, "SKU-001", created.SKU)
		require.Equal(t, "Widget", created.Name)
		require.Equal(t, 99.99, created.Price)
		require.Equal(t, 50, created.InitialStock)
	})

	t.Run("multiple events in sequence", func(t *testing.T) {
		p := product.NewProduct("PROD-001")
		require.NoError(t, p.ApplyEvent(product.ProductCreated{ProductID: "PROD-001", InitialStock: 100}))
		require.NoError(t, p.ReserveStock("ORDER-001", 10))
		require.NoError(t, p.ReserveStock("ORDER-002", 20))

		events := p.UncommittedEvents()

		assertions.AssertEventTypes(t, events, 
			"StockReserved",
			"StockReserved",
		)

		require.Len(t, events, 2)
		for i, id := range []string{"ORDER-001", "ORDER-002"} {
			reserved, ok := events[i].(product.StockReserved)
			require.True(t, ok)
			require.Equal(t, id, reserved.OrderID)
			require.Equal(t, 10*(i+1), reserved.Quantity)
		}
	})

	t.Run("diff shows field differences", func(t *testing.T) {
		expected := product.ProductCreated{
			ProductID:    "PROD-001",
			SKU:          "SKU-001",
			Name:         "Widget",
			Price:        99.99,
			InitialStock: 50,
		}

		actual := product.ProductCreated{
			ProductID:    "PROD-001",
			SKU:          "SKU-001",
			Name:         "Gadget",       // Different!
			Price:        79.99,           // Different!
			InitialStock: 50,
		}

		diff := assertions.DiffEvents([]any{expected}, []any{actual})
		t.Logf("Event diff:\n%v", diff)
		// Useful for debugging test failures
	})
}
```

---

## Part 4: Integration Tests

Start a disposable PostgreSQL instance with `make infra-up` from the
go-mink checkout. The fixture connects to a server that is already running,
creates a schema for the test and drops it during cleanup. See
[environment settings](/docs/guide/testing#environment-variables).
Check the verbose output for skips when the server is unavailable.

Create `internal/integration/integration_test.go` in the tutorial application.

```go
package integration_test

import (
    "testing"

    "github.com/stretchr/testify/require"
    "go-mink.dev/adapters"
    "go-mink.dev/adapters/postgres"
    "go-mink.dev/testing/containers"
)

func TestEventStore_Integration(t *testing.T) {
    fixture := containers.NewIntegrationTest(t)
    ctx := fixture.Context()
    db, err := postgres.NewAdapterWithDB(fixture.DB(), postgres.WithSchema(fixture.Schema()))
    require.NoError(t, err)
    require.NoError(t, db.Initialize(ctx))

    records := []adapters.EventRecord{
        {Type: "ProductCreated", Data: []byte(`{"sku":"A"}`)},
        {Type: "StockReserved", Data: []byte(`{"quantity":2}`)},
    }
    written, err := db.Append(ctx, "Product-1", records, adapters.NoStream)
    require.NoError(t, err)
    require.Len(t, written, 2)

    _, err = db.Append(ctx, "Product-1", records, adapters.NoStream)
    require.ErrorIs(t, err, adapters.ErrConcurrencyConflict)

    afterFirst, err := db.Load(ctx, "Product-1", 1)
    require.NoError(t, err)
    require.Len(t, afterFirst, 1)
    require.Equal(t, written[1].ID, afterFirst[0].ID)
}
```

The fixture owns the pool and needs it for cleanup. This test passes
serialized `adapters.EventRecord` values directly to the backend.
A test of `mink.EventStore` should pass domain events and use the registered
serializer. Test command dispatch, delivery and reading a view separately so
a successful append cannot hide a missing projection.

## Part 5: Test Helpers

Create shared test utilities in `internal/testing/helpers.go`:

```go
package testing

import (
	"context"
	"testing"
	"time"

	"go-mink.dev"
	"go-mink.dev/adapters/memory"
	"minkshop/internal/domain/product"
	"minkshop/internal/domain/cart"
	"minkshop/internal/domain/order"
)

// TestFixture provides common test setup.
type TestFixture struct {
	Store      *mink.EventStore
	Adapter    *memory.MemoryAdapter
	Ctx        context.Context
	CancelFunc context.CancelFunc
}

// NewTestFixture creates a new test fixture.
func NewTestFixture(t *testing.T) *TestFixture {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	adapter := memory.NewAdapter()
	store := mink.New(adapter)

	// Register all events
	store.RegisterEvents(product.AllEvents()...)
	store.RegisterEvents(cart.AllEvents()...)
	store.RegisterEvents(order.AllEvents()...)

	t.Cleanup(func() {
		cancel()
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})

	return &TestFixture{
		Store:      store,
		Adapter:    adapter,
		Ctx:        ctx,
		CancelFunc: cancel,
	}
}

// CreateProduct is a helper to create a product in tests.
func (f *TestFixture) CreateProduct(t *testing.T, id, sku, name string, price float64, stock int) *product.Product {
	t.Helper()

	p := product.NewProduct(id)
	if err := p.Create(sku, name, "Test product", price, stock); err != nil {
		t.Fatalf("Failed to create product: %v", err)
	}
	if err := f.Store.SaveAggregate(f.Ctx, p); err != nil {
		t.Fatalf("Failed to save product: %v", err)
	}
	return p
}

// CreateOrder is a helper to create an order in tests.
func (f *TestFixture) CreateOrder(t *testing.T, orderID, customerID string, items []order.OrderLineItem) *order.Order {
	t.Helper()

	o := order.NewOrder(orderID)
	if err := o.Place(customerID, "CART-1", items, order.ShippingAddress{
		Name: "Test", Street: "123 Test", City: "Test", State: "TS", PostalCode: "12345", Country: "Test",
	}, 0, 0); err != nil {
		t.Fatalf("Failed to place order: %v", err)
	}
	if err := f.Store.SaveAggregate(f.Ctx, o); err != nil {
		t.Fatalf("Failed to save order: %v", err)
	}
	return o
}
```

---

## Running Tests

```bash
# Run unit tests only
go test -short ./...

# Run all tests with a disposable PostgreSQL instance available
go test ./...

# Run tests with coverage
go test -coverprofile=coverage.out ./...
go tool cover -html=coverage.out

# Run specific test
go test -run TestProduct_Create ./internal/domain/product/

# Run tests with verbose output
go test -v ./internal/domain/...

# Run benchmark tests
go test -bench=. ./internal/...
```

---

## What's Next?

You've built comprehensive tests with:

- ✅ BDD-style aggregate testing
- ✅ Projection testing with fixtures
- ✅ Event assertions and diffing
- ✅ Integration tests with an isolated PostgreSQL schema
- ✅ Test helpers and fixtures

In **Part 6: Deployment and operations**, you'll:

- Add Prometheus metrics
- Integrate OpenTelemetry tracing
- Handle errors gracefully
- Deploy with Docker


**Next**: [Part 6: Deployment and operations →](/docs/tutorial/production)


---

## Testing Patterns Summary

| Pattern | When to Use |
|---------|-------------|
| **BDD Given/When/Then** | Aggregate behavior tests |
| **Event Assertions** | Verifying exact event output |
| **Projection Fixtures** | Testing read model updates |
| **Integration Tests** | End-to-end flows |
| **Test Containers** | Database integration |

---

:::tip
💡 **Best Practice**: Run unit tests on every commit, integration tests in CI. Provision PostgreSQL before running database tests and check the output for skips.
:::
