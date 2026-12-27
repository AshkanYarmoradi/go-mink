---
title: "ADR-004: Command Bus with Middleware Pipeline"
sidebar_position: 4
---

# ADR-004: Command Bus with Middleware Pipeline

| Status | Date | Deciders |
|--------|------|----------|
| Accepted | 2024-02-15 | Core Team |

## Context

Command handling in CQRS applications involves cross-cutting concerns:

1. **Validation**: Ensure commands are valid before processing
2. **Authorization**: Check if user can execute command
3. **Logging**: Record command execution for debugging
4. **Metrics**: Track command performance
5. **Idempotency**: Prevent duplicate processing
6. **Error Handling**: Recover from panics gracefully
7. **Correlation**: Track requests across services

We need a flexible way to compose these concerns without polluting handler logic.

## Decision

We will implement a **Command Bus** with a **Middleware Pipeline** pattern, inspired by HTTP middleware in Go.

### Architecture

```
Command ──▶ Middleware 1 ──▶ Middleware 2 ──▶ ... ──▶ Handler
                │                 │                      │
                ▼                 ▼                      ▼
            (before)          (before)              (execute)
                │                 │                      │
                ◀─────────────────◀──────────────────────┘
            (after)           (after)
```

### Middleware Interface

```go
// MiddlewareFunc is a function that handles a command
type MiddlewareFunc func(ctx context.Context, cmd Command) (CommandResult, error)

// Middleware wraps a handler with additional behavior
type Middleware func(next MiddlewareFunc) MiddlewareFunc
```

### Command Bus Implementation

`Dispatch` checks for a nil command or closed bus, looks up the handler
and takes a snapshot of the middleware list. It builds the chain in reverse
registration order and invokes the first registered wrapper outermost.
A missing handler returns an error before any middleware runs. Recovery
cannot intercept a failure during command type lookup or chain construction.

`Close` rejects new dispatches and drains calls already admitted. Initiate
shutdown outside a handler to avoid waiting on that same dispatch.

### Built-in Middleware

Install validation, recovery, logging, metrics, tracing, audit, tenant
context, timeout, idempotency and retry policies as needed. Their placement
determines which attempts they can observe. The bus itself knows nothing
about database transactions. A handler's error does not undo earlier
side effects. See the [middleware guide](/docs/advanced/advanced-patterns#built-in-middleware-reference).

## Consequences

### Positive

1. **Separation of Concerns**: Cross-cutting logic isolated from handlers
2. **Composability**: Mix and match middleware as needed
3. **Testability**: Test middleware independently
4. **Reusability**: Share middleware across commands
5. **Familiar Pattern**: Similar to HTTP middleware in Go
6. **Ordering Control**: Explicit middleware execution order

### Negative

1. **Debugging Complexity**: Stack traces span multiple functions
2. **Performance Overhead**: Each middleware adds function calls
3. **Order Sensitivity**: Middleware order matters (can be confusing)

### Neutral

1. **Configuration**: Need to configure middleware order explicitly
2. **Context Usage**: Heavy reliance on context for passing data

## Middleware Order

Decide which outcomes the application needs to observe. For example, this
chain records validation failures and deduplicated results, including
panics recovered downstream of the audit wrapper.

```go
bus := mink.NewCommandBus()
bus.Use(
    mink.CorrelationIDMiddleware(nil),
    mink.TenantMiddleware(nil, true),
    mink.AuditMiddleware(mink.DefaultAuditConfig(auditStore)),
    mink.RecoveryMiddleware(),
    mink.ValidationMiddleware(),
    mink.IdempotencyMiddleware(mink.DefaultIdempotencyConfig(idempotencyStore)),
)
```

Authenticate and authorize requests before consulting an idempotency
cache. Establish a trusted tenant before dispatch. The example excludes
missing-tenant failures from the audit trail because the tenant check runs
first. Install an outer audit wrapper if those failures should be recorded.

Put correlation before tracing so spans can include the ID. A retry wrapper
can re-run every inner operation. Restrict retries to classified failures and
handlers that are safe to repeat.

## Alternatives Considered

### Alternative 1: Decorator Pattern

**Description**: Wrap handlers with decorator classes.

**Pros**:
- Type-safe
- Clear interfaces

**Rejected because**:
- More verbose in Go
- Less flexible composition
- Doesn't match Go idioms

### Alternative 2: Event-Based Hooks

**Description**: Emit events before/after command execution.

**Pros**:
- Decoupled
- Can add listeners dynamically

**Rejected because**:
- Less control over execution order
- Harder to short-circuit (validation)
- Complex error handling

### Alternative 3: Aspect-Oriented Programming

**Description**: Use code generation for cross-cutting concerns.

**Rejected because**:
- Not idiomatic in Go
- Requires build-time tooling
- Magic behavior

### Alternative 4: Direct Handler Composition

**Description**: Each handler manually calls validation, logging, etc.

**Rejected because**:
- Code duplication
- Easy to forget steps
- Hard to enforce consistency

## References

- [Go HTTP Middleware Pattern](https://www.alexedwards.net/blog/making-and-using-middleware)
- [MediatR Pipeline Behaviors](https://github.com/jbogard/MediatR/wiki/Behaviors)
- [Axon Framework Interceptors](https://docs.axoniq.io/reference-guide/axon-framework/messaging-concepts/message-intercepting)
