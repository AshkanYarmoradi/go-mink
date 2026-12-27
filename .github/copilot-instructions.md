# Copilot Instructions for go-mink

## Project Context

go-mink is an Event Sourcing and CQRS library for Go. Think of it as "MartenDB for Go" - making event sourcing as easy as using a traditional ORM.

## Key Concepts

### Event Sourcing
- Store all changes as immutable events, not current state
- Rebuild state by replaying events
- Ordinary writes append events. Isolate explicitly authorized maintenance rewrites and verify replay afterward.

### CQRS
- Separate write model (aggregates) from read model (projections)
- Commands change state, queries read state
- Optimize each side independently

## Architecture Quick Reference

```
Commands → Command Bus → Aggregate → Events → Event Store
                                                    ↓
                                           Projection Engine
                                                    ↓
                                             Read Models → Queries
```

## Core Interfaces

### EventStoreAdapter (adapters must implement)
```go
type EventStoreAdapter interface {
    Append(ctx context.Context, streamID string, events []EventRecord, expectedVersion int64) ([]StoredEvent, error)
    Load(ctx context.Context, streamID string, fromVersion int64) ([]StoredEvent, error)
    GetStreamInfo(ctx context.Context, streamID string) (*StreamInfo, error)
    GetLastPosition(ctx context.Context) (uint64, error)
    Initialize(ctx context.Context) error
    Close() error
}
```

### Aggregate (domain models implement)
```go
type Aggregate interface {
    AggregateID() string
    AggregateType() string
    Version() int64
    ApplyEvent(event interface{}) error
    UncommittedEvents() []interface{}
    ClearUncommittedEvents()
}
```

### Projection (read models implement)
```go
type InlineProjection interface {
    Name() string
    HandledEvents() []string
    Apply(ctx context.Context, event StoredEvent) error
}
```

## Development Priorities

Use the [implementation review](../website/docs/advanced/architecture-review.md)
and [roadmap](../website/docs/roadmap.md). Verify the target commit and code
before treating a design proposal as implemented behavior. Inline and live
projections require explicit invocation.

## Coding Standards

### Go Idioms
- Use `context.Context` as first parameter
- Return `error` as last return value
- Use `Option` function pattern for configuration
- Prefer `errors.Is()` over type assertions
- Use sentinel errors: `var ErrNotFound = errors.New("mink: not found")`

### Naming Conventions
- Interface single method: use `-er` suffix (`Serializer`, `Subscriber`)
- Constructors: `NewXxx()` prefix
- Test files: `xxx_test.go`
- Test functions: `TestXxx_Method_Scenario`

### Error Handling
```go
// Define sentinel errors
var ErrConcurrencyConflict = errors.New("mink: concurrency conflict")

// Use typed errors for details
type ConcurrencyError struct {
    StreamID        string
    ExpectedVersion int64
    ActualVersion   int64
}

// Implement Is() for errors.Is() compatibility
func (e *ConcurrencyError) Is(target error) bool {
    return target == ErrConcurrencyConflict
}
```

### Testing Patterns
```go
// Table-driven tests
func TestEventStore_Append(t *testing.T) {
    tests := []struct {
        name    string
        input   Input
        want    Output
        wantErr error
    }{...}
    
    for _, tt := range tests {
        t.Run(tt.name, func(t *testing.T) {...})
    }
}

// BDD for aggregates (testing/bdd package)
bdd.Given(t, aggregate, previousEvents...).
    When(func() error { return aggregate.DoSomething() }).
    Then(expectedEvents...)
```

## Package Structure

Use the [package map](../website/docs/getting-started/architecture.md).
Keep driver behavior and administration in the relevant adapter. Define
small optional interfaces around callers' needs.

## PostgreSQL Schema

Check `eventStoreSchemaStatements` in `adapters/postgres/postgres.go`.
Compare runtime initialization and schema generation in tests.

## Common Tasks

### Adding a new adapter

Start with `adapters.EventStoreAdapter` and `testing/adaptertest.AssertEventStore`.
Follow the [implementation guide](../website/docs/guide/implementing-an-adapter.md).
Test optional support separately on the real backend.

### Adding a new feature
1. Check roadmap in `website/docs/roadmap.md` for phase alignment
2. Write tests first (TDD approach)
3. Implement feature
4. Add documentation
5. Update CHANGELOG.md

### Writing tests
- Unit tests: No external dependencies, fast
- Integration tests: Use `testing.Short()` skip
- Use testify: `assert` and `require`
- Use table-driven tests for multiple cases

## Don't Do

- Don't mutate events after storage
- Don't use `panic()` for recoverable errors
- Don't skip context propagation
- Don't use global state
- Don't break public API without version bump
- Don't add dependencies without discussion

## Reference Documentation

See [the documentation tree](../website/docs/) and
[testing guide](../website/docs/guide/testing.md).

## For Full Developer Instructions

See [AGENTS.md](../AGENTS.md) in the repository root for comprehensive development instructions including:
- Quick start setup
- Complete package structure
- Implementation guidelines with code examples
- Testing approach (unit, integration, BDD)
- PR guidelines and commit conventions
