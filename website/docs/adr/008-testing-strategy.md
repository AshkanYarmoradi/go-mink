---
title: "ADR-008: BDD Testing Strategy"
sidebar_position: 8
---

# ADR-008: BDD Testing Strategy

| Status | Date | Deciders |
|--------|------|----------|
| Accepted | 2024-04-01 | Core Team |

## Implementation notes

BDD exercises domain decisions. Adapter compatibility needs the same operations
against multiple implementations, including a real engine. Run
`testing/adaptertest.AssertEventStore` on an isolated store and use
`testing/readmodeltest` for supported mutations. See [adapter acceptance tests](/docs/guide/implementing-an-adapter).
The `testing/containers` helpers connect to running services. Compose or CI
provides the services. Verify that infrastructure tests actually ran.

## Context

Event-sourced systems require comprehensive testing at multiple levels:

1. **Aggregate Logic**: Domain rules and state transitions
2. **Projections**: Read model building from events
3. **Integration**: Full command-event-projection flow
4. **Infrastructure**: Database adapters, serialization

Traditional testing approaches have limitations:

- **State-based tests**: Don't verify events produced
- **Mock-heavy tests**: Don't catch integration issues
- **Integration tests only**: Too slow for TDD

We need a testing strategy that is:
- Expressive for domain logic
- Fast for development
- Comprehensive for production confidence

## Decision

We will implement a **BDD-style testing framework** with specialized utilities for event-sourced systems.

### Core Testing Package: `testing/bdd`

Given-When-Then pattern for aggregate tests:

```go
func TestOrder_Creation(t *testing.T) {
    order := NewOrder("order-123")

    bdd.Given(t, order).
        When(func() error {
            return order.Create("customer-456", items)
        }).
        Then(OrderCreated{
            OrderID:    "order-123",
            CustomerID: "customer-456",
            Items:      items,
        })
}

func TestOrder_CannotShipUnpaid(t *testing.T) {
    order := NewOrder("order-123")

    bdd.Given(t, order,
        OrderCreated{OrderID: "order-123"},
    ).
        When(func() error {
            return order.Ship("TRACK-123", "FedEx")
        }).
        ThenError(ErrOrderNotPaid)
}
```

### Implementation

Keep fixtures under `testing/` so production code stays independent of Go's
test runner. `bdd.Given` accepts a concrete aggregate and historical domain
events. `When` receives a closure that returns an error. Verify pending events
or the expected failure. Include an independent replay test because an
aggregate that only updates fields during command handling can pass a write
test but fail to reconstruct state.

### Event Assertions: `testing/assertions`

Use `AssertEventTypes` to check order, `AssertEventData` for whole values and
`DiffEvents` for two event slices. For generated values such as timestamps,
use a controlled clock or assert the stable fields and timestamp separately.

### Projection Testing: `testing/projections`

Configure the projection and fixture with the same repository via
`WithRepository`. Feed stored events or domain values and check the actual
view. Test retries, checkpoints and live notifications separately. An append
does not implicitly invoke inline handlers.

### Test Containers: `testing/containers`

`NewIntegrationTest` connects to a provisioned PostgreSQL service, allocates a
schema and registers cleanup. Pass its database and schema to
`postgres.NewAdapterWithDB` and call `Initialize`. Run real server tests for
transaction isolation and rollback. See the [testing guide](/docs/guide/testing)
for the current API and environment variables.

## Consequences

### Positive

1. **Expressive Tests**: Given-When-Then reads like requirements
2. **Fast Feedback**: Unit tests run in milliseconds
3. **Comprehensive**: Cover domain, projections, and integration
4. **Debugging**: Diff output helps identify issues
5. **Documentation**: Tests document expected behavior

### Negative

1. **Learning Curve**: New DSL to learn
2. **Maintenance**: Testing utilities need maintenance
3. **Custom Matchers**: Sometimes need domain-specific matchers

### Neutral

1. **Test Organization**: Need conventions for test structure
2. **Coverage**: Should aim for high coverage of domain logic

## Test Organization

```
myapp/
└── internal/
    ├── domain/
    │   └── order/
    │       ├── order.go
    │       ├── order_test.go          # BDD aggregate tests
    │       ├── events.go
    │       └── events_test.go         # Event serialization tests
    ├── projections/
    │   ├── order_summary.go
    │   └── order_summary_test.go      # Projection tests
    └── integration/
        └── integration_test.go        # Full flow tests
```

## References

- [BDD by Dan North](https://dannorth.net/introducing-bdd/)
- [Go testing package](https://pkg.go.dev/testing)
- [Testing Event Sourced Systems](https://www.eventstore.com/blog/testing-event-sourced-systems)
- [Ginkgo BDD Framework](https://onsi.github.io/ginkgo/)
