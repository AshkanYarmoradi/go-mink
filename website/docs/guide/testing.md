---
title: Testing
sidebar_position: 9
---

# Testing



---

## Testing Philosophy

Mink provides comprehensive testing utilities to make event-sourced systems easy to test. The testing packages follow BDD patterns and provide type-safe, expressive assertions.

### Testing Pyramid

```
         /\
        /  \         E2E Tests (few)
       /----\        - Full system integration
      /      \       - Database, projections, sagas
     /--------\      - CLI workflows (20-step E2E)
    /          \     Integration Tests (some)
   /------------\    - Adapter tests
  /              \   - Projection tests
 /----------------\  - CLI commands (67 integration tests)
/                  \ Unit Tests (many)
/--------------------\
                      - Aggregate logic
                      - Command validation
                      - Event handlers
                      - CLI helpers (~200 tests)
```

---

## Testing Packages

Mink includes a comprehensive suite of testing utilities:

| Package | Purpose |
|---------|---------|
| `testing/bdd` | BDD-style Given-When-Then fixtures |
| `testing/assertions` | Event assertions and diffing |
| `testing/projections` | Projection testing helpers |
| `testing/sagas` | Saga testing fixtures |
| `testing/adaptertest` | Shared stream behavior, error and concurrency contract |
| `testing/readmodeltest` | Cross-backend read-model mutation suites |
| `testing/benchmarks` | Comparable operation and scale workloads |
| `testing/containers` | Connect to running PostgreSQL and Kafka services |
| `testing/testutil` | Mock adapters and helpers |

---

## BDD-Style Testing

The `testing/bdd` package provides Given-When-Then style test fixtures.

### Aggregate Testing

```go
import "go-mink.dev/testing/bdd"

func TestOrderCanBeCreated(t *testing.T) {
    order := NewOrder("order-123")

    bdd.Given(t, order).
        When(func() error {
            return order.Create("customer-456")
        }).
        Then(
            OrderCreated{
                OrderID:    "order-123",
                CustomerID: "customer-456",
            },
        )
}

func TestCannotAddItemToShippedOrder(t *testing.T) {
    order := NewOrder("order-123")

    bdd.Given(t, order,
        OrderCreated{OrderID: "order-123", CustomerID: "customer-456"},
        OrderShipped{OrderID: "order-123"},
    ).
        When(func() error {
            return order.AddItem("SKU-001", 1, 29.99)
        }).
        ThenError(ErrOrderAlreadyShipped)
}

func TestErrorMessageContains(t *testing.T) {
    order := NewOrder("order-123")

    bdd.Given(t, order,
        OrderCreated{OrderID: "order-123", CustomerID: "customer-456"},
    ).
        When(func() error {
            return order.AddItem("SKU-001", 0, 29.99) // Invalid quantity
        }).
        ThenErrorContains("quantity must be positive")
}

func TestNoEventsProduced(t *testing.T) {
    order := NewOrder("order-123")

    bdd.Given(t, order,
        OrderCreated{OrderID: "order-123", CustomerID: "customer-456"},
    ).
        When(func() error {
            // Already created, no new events
            return nil
        }).
        ThenNoEvents()
}
```

### Command Bus Testing

```go
func TestCommandBusIntegration(t *testing.T) {
    bus := mink.NewCommandBus()
    store := mink.New(memory.NewAdapter())

    // Register handlers...

    bdd.GivenCommand(t, bus, store).
        WithContext(ctx).
        WithExistingEvents("order-123",
            OrderCreated{OrderID: "order-123", CustomerID: "cust-456"},
        ).
        When(AddItemCommand{
            OrderID:  "order-123",
            SKU:      "SKU-001",
            Quantity: 2,
        }).
        ThenSucceeds().
        ThenReturnsAggregateID("order-123").
        ThenReturnsVersion(2)
}

func TestCommandFailure(t *testing.T) {
    bus := mink.NewCommandBus()

    bdd.GivenCommand(t, bus, nil).
        When(InvalidCommand{}).
        ThenFails(mink.ErrValidationFailed)
}
```

---

## Event Assertions

The `testing/assertions` package provides utilities for asserting event properties.

### Basic Assertions

```go
import "go-mink.dev/testing/assertions"

func TestOrderCreation(t *testing.T) {
    order := NewOrder("order-123")
    order.Create("customer-456")
    order.AddItem("SKU-001", 2, 29.99)

    events := order.UncommittedEvents()

    // Assert event types
    assertions.AssertEventTypes(t, events, "OrderCreated", "ItemAdded")

    // Assert event count
    assertions.AssertEventCount(t, events, 2)

    // Assert first event data
    assertions.AssertFirstEvent(t, events, OrderCreated{
        OrderID:    "order-123",
        CustomerID: "customer-456",
    })

    // Assert last event
    assertions.AssertLastEvent(t, events, ItemAdded{
        OrderID:  "order-123",
        SKU:      "SKU-001",
        Quantity: 2,
        Price:    29.99,
    })

    // Assert event at specific index
    assertions.AssertEventAtIndex(t, events, 0, OrderCreated{
        OrderID:    "order-123",
        CustomerID: "customer-456",
    })
}
```

### Contains Assertions

```go
func TestContainsAssertions(t *testing.T) {
    events := []interface{}{
        OrderCreated{OrderID: "123"},
        ItemAdded{SKU: "SKU-1"},
        ItemAdded{SKU: "SKU-2"},
        OrderShipped{OrderID: "123"},
    }

    // Assert contains specific event
    assertions.AssertContainsEvent(t, events, ItemAdded{SKU: "SKU-1"})

    // Assert contains event type
    assertions.AssertContainsEventType(t, events, "OrderShipped")

    // Assert no events (fails if not empty)
    assertions.AssertNoEvents(t, []interface{}{})
}
```

### Event Diffing

```go
func TestEventDiffing(t *testing.T) {
    expected := []interface{}{
        OrderCreated{OrderID: "123", CustomerID: "cust-1"},
        ItemAdded{SKU: "SKU-1", Quantity: 2},
    }

    actual := []interface{}{
        OrderCreated{OrderID: "123", CustomerID: "cust-2"}, // Different customer
        ItemAdded{SKU: "SKU-1", Quantity: 3},               // Different quantity
    }

    // Get differences
    diffs := assertions.DiffEvents(expected, actual)

    // Format for display
    if len(diffs) > 0 {
        t.Error(assertions.FormatDiffs(diffs))
    }

    // Or use assertion helper
    assertions.AssertEventsEqual(t, expected, actual)
}
```

### Event Matchers

```go
func TestEventMatchers(t *testing.T) {
    events := []interface{}{
        OrderCreated{OrderID: "123"},
        ItemAdded{SKU: "SKU-1"},
        ItemAdded{SKU: "SKU-2"},
    }

    // Match by type
    typeMatch := assertions.MatchEventType("ItemAdded")
    assertions.AssertAnyMatch(t, events, typeMatch)

    // Match specific event
    eventMatch := assertions.MatchEvent(ItemAdded{SKU: "SKU-1"})
    assertions.AssertAnyMatch(t, events, eventMatch)

    // Assert all match
    allItems := []interface{}{
        ItemAdded{SKU: "SKU-1"},
        ItemAdded{SKU: "SKU-2"},
    }
    assertions.AssertAllMatch(t, allItems, assertions.MatchEventType("ItemAdded"))

    // Assert none match
    assertions.AssertNoneMatch(t, events, assertions.MatchEventType("OrderCancelled"))

    // Count matches
    count := assertions.CountMatches(events, assertions.MatchEventType("ItemAdded"))
    assert.Equal(t, 2, count)

    // Filter events
    filtered := assertions.FilterEvents(events, assertions.MatchEventType("ItemAdded"))
    assert.Len(t, filtered, 2)
}
```

---

## Projection Testing

The `testing/projections` package provides fixtures for testing projections.

### Inline Projection Testing

```go
import "go-mink.dev/testing/projections"

func TestOrderSummaryProjection(t *testing.T) {
    repo := mink.NewInMemoryRepository(func(row *OrderSummary) string { return row.ID })
    projection := &OrderSummaryProjection{repo: repo}

    projections.TestProjection[OrderSummary](t, projection).
        WithRepository(repo).
        GivenEvents(
            mink.StoredEvent{
                StreamID: "order-123",
                Type:     "OrderCreated",
                Data:     []byte(`{"order_id":"order-123","customer_id":"cust-456"}`),
            },
            mink.StoredEvent{
                StreamID: "order-123",
                Type:     "ItemAdded",
                Data:     []byte(`{"sku":"SKU-1","quantity":2,"price":29.99}`),
            },
        ).
        ThenReadModel("order-123", OrderSummary{
            ID:          "order-123",
            CustomerID:  "cust-456",
            ItemCount:   2,
            TotalAmount: 59.98,
        })
}
```

### Testing with Domain Events

```go
func TestProjectionWithDomainEvents(t *testing.T) {
    repo := mink.NewInMemoryRepository(func(row *OrderSummary) string { return row.ID })
    projection := &OrderSummaryProjection{repo: repo}

    projections.TestProjection[OrderSummary](t, projection).
        WithRepository(repo).
        GivenDomainEvents("order-123",
            OrderCreated{OrderID: "order-123", CustomerID: "cust-456"},
            ItemAdded{OrderID: "order-123", SKU: "SKU-1", Quantity: 2, Price: 29.99},
        ).
        ThenReadModelExists("order-123")
}
```

### Read Model Assertions

```go
func TestReadModelAssertions(t *testing.T) {
    repo := mink.NewInMemoryRepository(func(row *OrderSummary) string { return row.ID })
    projection := &OrderSummaryProjection{repo: repo}

    fixture := projections.TestProjection[OrderSummary](t, projection).
        WithRepository(repo).
        GivenDomainEvents("order-123",
            OrderCreated{OrderID: "order-123", CustomerID: "cust-456"},
        )

    // Assert existence
    fixture.ThenReadModelExists("order-123")

    // Assert non-existence
    fixture.ThenReadModelNotExists("order-456")

    // Assert count
    fixture.ThenReadModelCount(1)

    // Custom assertion
    fixture.ThenReadModelMatches("order-123", func(t testing.TB, rm *OrderSummary) {
        assert.Equal(t, "cust-456", rm.CustomerID)
        assert.Equal(t, 0, rm.ItemCount)
    })
}
```

### Projection Engine Testing

```go
func TestProjectionEngine(t *testing.T) {
    projection := &testutil.MockProjection{ProjectionName: "OrderSummary"}
    fixture := projections.TestEngine(t).RegisterInline(projection).Start()
    defer fixture.Stop()

    fixture.AppendEvents("order-123", OrderCreated{OrderID: "order-123"})
    events, err := fixture.Store().LoadEventsFromPosition(t.Context(), 0, 10)
    require.NoError(t, err)
    require.NoError(t, fixture.Engine().ProcessInlineProjections(t.Context(), events))
    require.Len(t, projection.Applied, 1)
}
```

`AppendEvents` only persists. Invoke inline delivery explicitly and check the
resulting state. A worker reporting zero lag alone does not demonstrate that
the expected handler ran.

## Saga Testing

The `testing/sagas` package provides fixtures for testing sagas and process managers.

### Basic Saga Testing

```go
import "go-mink.dev/testing/sagas"

func TestOrderFulfillmentSaga(t *testing.T) {
    saga := NewOrderFulfillmentSaga("saga-123")

    sagas.TestSaga(t, saga).
        GivenEvents(
            mink.StoredEvent{
                Type: "OrderCreated",
                Data: []byte(`{"order_id":"order-123"}`),
            },
        ).
        ThenCommands(
            RequestPaymentCommand{OrderID: "order-123"},
        ).
        ThenNotCompleted()
}

func TestSagaCompletion(t *testing.T) {
    saga := NewOrderFulfillmentSaga("saga-123")

    sagas.TestSaga(t, saga).
        GivenEvents(
            mink.StoredEvent{Type: "OrderCreated", Data: []byte(`{"order_id":"order-123"}`)},
            mink.StoredEvent{Type: "PaymentReceived", Data: []byte(`{"order_id":"order-123"}`)},
            mink.StoredEvent{Type: "InventoryReserved", Data: []byte(`{"order_id":"order-123"}`)},
            mink.StoredEvent{Type: "OrderShipped", Data: []byte(`{"order_id":"order-123"}`)},
        ).
        ThenCompleted()
}
```

### Saga Command Assertions

```go
func TestSagaCommandAssertions(t *testing.T) {
    saga := NewOrderFulfillmentSaga("saga-123")

    sagas.TestSaga(t, saga).
        GivenEvents(
            mink.StoredEvent{Type: "OrderCreated", Data: []byte(`{"order_id":"order-123"}`)},
            mink.StoredEvent{Type: "PaymentReceived", Data: []byte(`{"order_id":"order-123"}`)},
        ).
        ThenCommandCount(2).
        ThenFirstCommand(RequestPaymentCommand{OrderID: "order-123"}).
        ThenLastCommand(ReserveInventoryCommand{OrderID: "order-123"}).
        ThenContainsCommand(RequestPaymentCommand{OrderID: "order-123"})
}
```

### Saga State Testing

```go
func TestSagaState(t *testing.T) {
    saga := NewOrderFulfillmentSaga("saga-123")

    sagas.TestSaga(t, saga).
        GivenEvents(
            mink.StoredEvent{Type: "PaymentReceived", Data: []byte(`{}`)},
        ).
        ThenState(SagaStateAwaitingInventory)
}
```

### Compensation Testing

```go
func TestSagaCompensation(t *testing.T) {
    saga := NewOrderFulfillmentSaga("saga-123")

    sagas.TestCompensation(t, saga).
        GivenFailureAfter(
            mink.StoredEvent{Type: "OrderCreated", Data: []byte(`{"order_id":"order-123"}`)},
            mink.StoredEvent{Type: "PaymentReceived", Data: []byte(`{"order_id":"order-123"}`)},
            mink.StoredEvent{Type: "InventoryFailed", Data: []byte(`{"order_id":"order-123"}`)},
        ).
        ThenCompensates(
            RefundPaymentCommand{OrderID: "order-123"},
            CancelOrderCommand{OrderID: "order-123"},
        )
}
```

---

## Test Containers

The `testing/containers` package connects to services you provision.
`StartPostgres` checks a local PostgreSQL instance and skips on a readiness
timeout. `StartKafka` uses `TEST_KAFKA_BROKERS`. Neither starts Docker.

### Starting PostgreSQL

Start the disposable services with `make infra-up`. For a test with an
isolated schema use `containers.NewIntegrationTest(t)`. For direct control,
create and drop a schema with the same container handle.

### Test Isolation with Schemas

```go
func TestWithIsolatedSchema(t *testing.T) {
    container := containers.StartPostgres(t)
    ctx := context.Background()
    db := container.MustDB(ctx)

    // Create an isolated schema for this test: "test_order_<UnixNano>"
    schema, err := container.CreateSchema(ctx, db, "test_order")
    require.NoError(t, err)
    t.Cleanup(func() {
        // Drop it through the same container handle that created it —
        // DropSchema refuses a schema this instance did not create.
        _ = container.DropSchema(context.Background(), db, schema)
        _ = db.Close()
    })

    // Point the adapter at the schema and initialize mink's tables in it
    adapter, err := postgres.NewAdapterWithBorrowedDB(db, postgres.WithSchema(schema))
    require.NoError(t, err)
    require.NoError(t, adapter.Initialize(ctx))

    // Run tests with isolated data...
}
```

`CreateSchema` names the schema `<prefix>_<UnixNano>`. The prefix must be a plain identifier
(`^[A-Za-z_][A-Za-z0-9_]*$`) of at most 43 bytes (`containers.MaxSchemaPrefixBytes`), so the
generated name always fits PostgreSQL's 63-byte identifier limit and the server can never
silently truncate the uniqueness suffix away; anything else fails with
`containers.ErrInvalidSchemaPrefix` before the database is contacted
(`NewIntegrationTest(containers.WithSchemaPrefix(...))` fails the test the same way).
`DropSchema` runs two checks, in this order, before any SQL is sent:

1. **Identifier validation** — the name must be a plain identifier of at most 63 bytes
   (`containers.MaxSchemaNameBytes`), which every `CreateSchema` result satisfies; anything
   else fails with `containers.ErrInvalidSchemaName`. This stops a caller-supplied name from
   escaping the quoted identifier (SQL injection) or being silently truncated by PostgreSQL
   onto an existing 63-byte schema.
2. **Ownership** — the name must have been returned by `CreateSchema` on the *same*
   `PostgresContainer` instance; otherwise it fails with `containers.ErrSchemaNotOwned`. A
   valid identifier says nothing about whose schema it is, so `public`, another test's
   schema, or a schema created through a different `StartPostgres` handle are all refused
   and left in place. Validation runs first, so a malformed name never yields
   `ErrSchemaNotOwned`.

Together the two rules mean a test can drop only the schemas its own container instance
created. Ownership is recorded only after `CREATE SCHEMA` succeeds and lives for the
lifetime of the instance — a drop does not forget it, so `DropSchema` stays idempotent
(`DROP SCHEMA IF EXISTS … CASCADE`) and cleanup may run twice — and the set is guarded by a
mutex, so one handle may be shared by parallel subtests. Keep the handle that created a
schema to clean it up (`NewIntegrationTest` does). `DropSchemaUnsafe(ctx, db, name)` is the
explicit escape hatch for a schema created elsewhere (another handle, a previous process
that crashed before its cleanup ran, by hand): it applies the same identifier validation but
no ownership check, confers no ownership, and will drop `public` if asked.

### Integration Test Fixture

```go
func TestFullIntegration(t *testing.T) {
    it := containers.NewIntegrationTest(t)
    adapter, err := postgres.NewAdapterWithBorrowedDB(it.DB(), postgres.WithSchema(it.Schema()))
    require.NoError(t, err)
    require.NoError(t, adapter.Initialize(it.Context()))
    adaptertest.AssertEventStore(t, adapter)
}
```

The fixture drops its schema before closing its database handle. Avoid
closing that shared handle early. Use `go-mink.dev/testing/adaptertest` for
the [event store contract](/docs/guide/implementing-an-adapter).

### Full Stack Testing

`NewFullStackTest` embeds the integration fixture. It does not construct an
event store, command bus or projection engine. Compose them in application
code and use `adapter.Initialize` for the runtime schema. Alternatively, `SetupMinkSchema` initializes the adapter tables and idempotency
store in the isolated fixture schema.

## Mock Adapters

The `testing/testutil` package provides mock implementations for testing.

### Mock Event Store Adapter

```go
import "go-mink.dev/testing/testutil"

func TestWithMockAdapter(t *testing.T) {
    adapter := &testutil.MockAdapter{}
    store := mink.New(adapter)

    // Configure mock behavior
    adapter.AppendErr = mink.ErrConcurrencyConflict

    // Test error handling
    err := store.Append(t.Context(), "order-123", []any{OrderCreated{OrderID: "order-123"}})
    assert.ErrorIs(t, err, mink.ErrConcurrencyConflict)
}
```

### Mock Projection

```go
func TestWithMockProjection(t *testing.T) {
    projection := &testutil.MockProjection{
        ProjectionName: "TestProjection",
        EventTypes: []string{"OrderCreated", "ItemAdded"},
    }
    err := projection.Apply(t.Context(), mink.StoredEvent{Type: "OrderCreated"})
    require.NoError(t, err)
    assert.Len(t, projection.Applied, 1)
}
```

## Running Tests

### Unit Tests Only

```bash
# No infrastructure required
go test -short ./...
```

### All Tests with Infrastructure

```bash
# Provision PostgreSQL and Kafka and supply the test environment.
make test

# For a specific adapter, point TEST_DATABASE_URL to a disposable database.
go test -count=1 -v -run '^TestEventStoreContract$' ./adapters/postgres
```

### Tests with Coverage

```bash
make test-coverage

# View HTML report
go tool cover -html=coverage.out
```

### Environment Variables

The PostgreSQL helper uses the following local settings. `TEST_DATABASE_URL`
is a separate full connection string used by adapter and end-to-end tests.
Configure both paths to refer to the intended disposable environment.

| Variable | Default | Description |
|----------|---------|-------------|
| `POSTGRES_DB` | `mink_test` | Database name |
| `POSTGRES_USER` | `postgres` | Username |
| `POSTGRES_PASSWORD` | `postgres` | Password |
| `POSTGRES_PORT` | `5432` | Host port |

---

## CLI Testing

### CLI Test Categories

Run short tests for command parsing, output, config and path handling.
The database-backed tests require a disposable instance and a configured
`TEST_DATABASE_URL`. On platforms that prohibit symlinks, verify link cases
on a separate runner with that capability.

### Running CLI Tests

```bash
# From the repository root, with TEST_DATABASE_URL set for integration cases
make infra-up
go test -count=1 -cover -timeout 180s ./cli/commands
go test -count=1 -run 'TestE2E' -v ./cli/commands
go test -short ./cli/...
```

### CLI E2E Test Workflows

**`TestE2E_CompleteCliWorkflow`** exercises a full 20-step workflow:

```go
// This test executes these steps against real PostgreSQL:
// 1. Initialize mink project (mink.yaml)
// 2. Generate Order aggregate with events
// 3. Generate OrderSummary projection
// 4. Generate CreateOrder command
// 5. Create migration file
// 6. Check migration status (pending)
// 7. Apply migration (CREATE TABLE)
// 8. Insert test events into database
// 9. List streams (stream list)
// 10. Get stream events (stream events order-e2e-001)
// 11. Get stream stats (stream stats)
// 12. Export stream to JSON (stream export)
// 13. Create projection checkpoint
// 14. Get projection status (projection status)
// 15. Pause projection (projection pause)
// 16. Resume projection (projection resume)
// 17. Rebuild projection (projection rebuild)
// 18. Run diagnostics (diagnose)
// 19. Rollback migration (DROP TABLE)
// 20. Final verification
```

Additional E2E tests:
- **`TestE2E_MultiAggregateWorkflow`** - 3 aggregates + 3 projections
- **`TestE2E_MigrationLifecycle`** - Full up/down migration cycle
- **`TestE2E_ProjectionManagement`** - List, status, pause, resume, rebuild

### CLI Test Coverage by Package

Run `go test -count=1 -cover ./cli/...` with the intended environment.
Review skipped tests before comparing coverage across runs.

## Best Practices

### 1. Test Aggregate Logic First

```go
// Good: Test aggregate behavior in isolation
func TestOrderLogic(t *testing.T) {
    order := NewOrder("123")
    bdd.Given(t, order).
        When(func() error { return order.Create("c1") }).
        Then(OrderCreated{OrderID: "123", CustomerID: "c1"})
}
```

### 2. Use BDD for Readability

```go
// Good: Clear Given-When-Then structure
bdd.Given(t, aggregate, previousEvents...).
    When(commandFunc).
    Then(expectedEvents...)

// Avoid: Imperative test code that's hard to read
order.ApplyEvent(event1)
order.ApplyEvent(event2)
err := order.DoSomething()
assert.NoError(t, err)
events := order.UncommittedEvents()
assert.Len(t, events, 1)
```

### 3. Isolate Integration Tests

```go
// Good: Use schema isolation (prefix: a plain identifier of at most 43 bytes —
// CreateSchema appends the unique suffix, so don't build it from t.Name())
schema, err := container.CreateSchema(ctx, db, "test_order")
require.NoError(t, err)
// Drop through the handle that created it: DropSchema refuses any other schema
t.Cleanup(func() { _ = container.DropSchema(context.Background(), db, schema) })
```

### 4. Skip Slow Tests in Short Mode

```go
func TestIntegration(t *testing.T) {
    if testing.Short() {
        t.Skip("Skipping integration test")
    }
    // ...
}
```

### 5. Use Table-Driven Tests

```go
func TestOrderValidation(t *testing.T) {
    tests := []struct {
        name    string
        command AddItemCommand
        wantErr error
    }{
        {"valid", AddItemCommand{SKU: "SKU-1", Qty: 1}, nil},
        {"zero quantity", AddItemCommand{SKU: "SKU-1", Qty: 0}, ErrInvalidQuantity},
        {"empty SKU", AddItemCommand{SKU: "", Qty: 1}, ErrInvalidSKU},
    }

    for _, tt := range tests {
        t.Run(tt.name, func(t *testing.T) {
            err := tt.command.Validate()
            assert.ErrorIs(t, err, tt.wantErr)
        })
    }
}
```

---

Next: [Security](/docs/advanced/security)
