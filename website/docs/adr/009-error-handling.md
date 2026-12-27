---
title: "ADR-009: Sentinel Errors with Typed Wrappers"
sidebar_position: 9
---

# ADR-009: Sentinel Errors with Typed Wrappers

| Status | Date | Deciders |
|--------|------|----------|
| Accepted | 2024-01-20 | Core Team |

## Context

Error handling in Go requires deliberate design. go-mink needs to:

1. **Identify Error Types**: Let callers check for specific errors
2. **Provide Context**: Include relevant details (stream ID, version)
3. **Support Wrapping**: Work with `errors.Is` and `errors.As`
4. **Be Idiomatic**: Follow Go conventions

Common approaches:
- Sentinel errors (`var ErrNotFound = errors.New("not found")`)
- Typed errors (`type NotFoundError struct{}`)
- Error codes
- Multiple return values

## Decision

We will use **Sentinel Errors** for error type identification combined with **Typed Error Wrappers** for additional context.

### Sentinel Errors

Callers use categories such as `mink.ErrConcurrencyConflict`,
`mink.ErrStreamNotFound` and `mink.ErrHandlerNotFound`. Test with
`errors.Is` so wrapping with context preserves classification.

### Typed Error Wrappers

`*mink.ConcurrencyError` carries a stream ID and expected and actual
versions. `*mink.ValidationError` carries command and field information.
An adapter can expose the same error category with a different concrete
type. Handle the category even if specific details are unavailable.

### Error Checking

```go
if errors.Is(err, mink.ErrConcurrencyConflict) {
    var conflict *mink.ConcurrencyError
    if errors.As(err, &conflict) {
        log.Printf("expected %d, observed %d", conflict.ExpectedVersion, conflict.ActualVersion)
    }
    // Reload state and evaluate the command again before retrying.
}
```

### Convenience Functions

Use the standard [Go errors package](https://pkg.go.dev/errors) for
classification. `errors.As` requires a pointer to the target variable.
Do not parse error text to decide whether to retry.

### Creating Errors

Construct domain failures with `mink.NewValidationError("CreateOrder",
"CustomerID", "required")`. When adding context to a recoverable error,
preserve the cause with `fmt.Errorf("save order: %w", err)`.

## Consequences

### Positive

1. **Simple Checks**: `errors.Is(err, ErrConcurrencyConflict)` is easy
2. **Rich Details**: Typed errors provide context
3. **Idiomatic**: Follows Go 1.13+ error handling
4. **Wrapping Support**: Works with error chains
5. **Discoverability**: Sentinels are easy to find in docs

### Negative

1. **Dual System**: Both sentinels and types to maintain
2. **Is() Implementation**: Must remember to implement `Is()`
3. **Documentation**: Need to document both forms

### Neutral

1. **Migration**: Error text can change across releases
2. **Testing**: Can test both sentinel and typed error

## Error Handling Patterns

### In Handlers

`Dispatch` returns a result and a Go error. Check both. A non-nil
`result.Error` can carry the only explanation for an unsuccessful result.

```go
result, err := bus.Dispatch(ctx, cmd)
if err != nil {
    return err
}
if result.Error != nil {
    return result.Error
}
if !result.IsSuccess() {
    return errors.New("command did not succeed")
}
```

### In API Layer

The service decides how to map a validation failure, missing resource or
conflict to a response. Avoid exposing driver diagnostics, command payloads
or internal keys to clients. A post-handler audit failure can occur after
a commit. An error alone cannot establish that retrying is safe.

## Alternatives Considered

### Alternative 1: Sentinel Errors Only

**Description**: Only use `var ErrX = errors.New("x")`.

**Rejected because**:
- No way to include context (stream ID, version)
- Callers can't get details without parsing message

### Alternative 2: Typed Errors Only

**Description**: Only use `type XError struct{}`.

**Rejected because**:
- Requires `errors.As` for checking (more verbose)
- Less discoverable in documentation
- Harder to remember struct names

### Alternative 3: Error Codes

**Description**: Use numeric or string codes.

**Rejected because**:
- Not idiomatic Go
- Requires lookup tables
- Less type safety

### Alternative 4: Multiple Return Values

**Description**: Return `(result, errType, errDetails)`.

**Rejected because**:
- Not idiomatic Go
- Complicates function signatures
- Doesn't compose well

## References

- [Go 1.13 Error Handling](https://go.dev/blog/go1.13-errors)
- [Working with Errors in Go 1.13](https://go.dev/blog/go1.13-errors)
- [Error Handling in Go](https://go.dev/doc/effective_go#errors)
- [Don't Just Check Errors, Handle Them Gracefully](https://dave.cheney.net/2016/04/27/dont-just-check-errors-handle-them-gracefully)
