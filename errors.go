// Package mink provides event sourcing and CQRS primitives for Go applications.
// It offers a simple, flexible API for building event-sourced systems with
// support for multiple database backends.
package mink

import (
	"errors"
	"fmt"
	"reflect"
	"runtime"

	"go-mink.dev/adapters"
)

// Sentinel errors for common error conditions.
// Use errors.Is() to check for these errors.
// These errors are aliases to the adapters package errors for compatibility.
var (
	// ErrStreamNotFound indicates the requested stream does not exist.
	ErrStreamNotFound = adapters.ErrStreamNotFound

	// ErrConcurrencyConflict indicates an optimistic concurrency violation.
	ErrConcurrencyConflict = adapters.ErrConcurrencyConflict

	// ErrEventNotFound indicates the requested event does not exist.
	ErrEventNotFound = errors.New("mink: event not found")

	// ErrSerializationFailed indicates event serialization/deserialization failed.
	ErrSerializationFailed = errors.New("mink: serialization failed")

	// ErrBinarySerializerUnsupported indicates a binary serializer (e.g.
	// serializer/msgpack or serializer/protobuf, whose output is not valid JSON
	// text) was paired with an event-store adapter that persists event data in a
	// JSON/JSONB column (see adapters.JSONDataAdapter, implemented by the
	// PostgreSQL adapter). New records the error. The standard Append and
	// SaveAggregate paths return it before attempting a write.
	ErrBinarySerializerUnsupported = errors.New("mink: binary serializer is not supported by a JSON-backed event store adapter")

	// ErrEventTypeNotRegistered indicates an unknown event type was encountered.
	ErrEventTypeNotRegistered = errors.New("mink: event type not registered")

	// ErrUnregisteredEventType indicates an aggregate-replay event whose type is not
	// registered, so it deserialized to the map fallback and would be silently dropped
	// from the rebuilt aggregate state. Returned by LoadAggregate under WithStrictReplay.
	ErrUnregisteredEventType = errors.New("mink: unregistered event type on aggregate replay")

	// ErrNilAggregate indicates a nil aggregate was passed.
	ErrNilAggregate = errors.New("mink: nil aggregate")

	// ErrAggregateTypeNotRegistered indicates no factory is registered for an aggregate type.
	ErrAggregateTypeNotRegistered = errors.New("mink: aggregate type not registered")

	// ErrCommandUnsuccessful indicates a command returned an unsuccessful result with no error.
	ErrCommandUnsuccessful = errors.New("mink: command returned unsuccessful result")

	// ErrSagaTimedOut indicates a saga exceeded its configured timeout and was compensated.
	ErrSagaTimedOut = errors.New("mink: saga timed out")

	// ErrNilStore indicates a nil event store was passed.
	ErrNilStore = errors.New("mink: nil event store")

	// ErrNilAuditStore indicates the audit middleware was configured with a nil
	// Store. It is surfaced (only) when the middleware is fail-closed.
	ErrNilAuditStore = errors.New("mink: nil audit store")

	// ErrEmptyStreamID indicates an empty stream ID was provided.
	ErrEmptyStreamID = adapters.ErrEmptyStreamID

	// ErrNoEvents indicates no events were provided for append.
	ErrNoEvents = adapters.ErrNoEvents

	// ErrEventTooLarge indicates an event's serialized data exceeds the configured
	// maximum size (see WithMaxEventSize).
	ErrEventTooLarge = errors.New("mink: event too large")

	// ErrInvalidVersion indicates an invalid version number was provided.
	ErrInvalidVersion = adapters.ErrInvalidVersion

	// ErrAdapterClosed indicates the adapter has been closed.
	ErrAdapterClosed = adapters.ErrAdapterClosed

	// ErrSubscriptionNotSupported indicates the adapter does not support subscriptions.
	ErrSubscriptionNotSupported = errors.New("mink: adapter does not support subscriptions")

	// ErrFilteredFeedNotSupported indicates the adapter does not implement
	// FilteredFeedAdapter (the filtered load-from-position read).
	ErrFilteredFeedNotSupported = errors.New("mink: adapter does not support filtered feed reads")

	// ErrRewriteNotSupported indicates that the adapter lacks the in-place
	// rewrite capability required by ReEncryptStreamInPlace, including a
	// conditional rewrite when WithRequiredConditionalRewrites is set.
	ErrRewriteNotSupported = errors.New("mink: adapter does not support in-place event rewrite")

	// Command and handler related errors

	// ErrHandlerNotFound indicates no handler is registered for a command type.
	ErrHandlerNotFound = errors.New("mink: handler not found")

	// ErrValidationFailed indicates command validation failed.
	ErrValidationFailed = errors.New("mink: validation failed")

	// ErrCommandAlreadyProcessed indicates an idempotent command was already processed.
	ErrCommandAlreadyProcessed = errors.New("mink: command already processed")

	// ErrNilCommand indicates a nil command was passed.
	ErrNilCommand = errors.New("mink: nil command")

	// ErrHandlerPanicked indicates a handler panicked during execution.
	ErrHandlerPanicked = errors.New("mink: handler panicked")

	// ErrCommandBusClosed indicates the command bus has been closed.
	ErrCommandBusClosed = errors.New("mink: command bus closed")

	// Outbox-related errors

	// ErrOutboxMessageNotFound indicates the requested outbox message does not exist.
	ErrOutboxMessageNotFound = adapters.ErrOutboxMessageNotFound

	// ErrOutboxStoreClosed indicates the outbox store has been closed.
	ErrOutboxStoreClosed = errors.New("mink: outbox store closed")

	// ErrPublisherNotFound indicates no publisher is registered for a destination.
	ErrPublisherNotFound = errors.New("mink: publisher not found for destination")

	// ErrOutboxProcessorRunning indicates the outbox processor is already running.
	ErrOutboxProcessorRunning = errors.New("mink: outbox processor already running")
)

// ConcurrencyError provides detailed information about a concurrency conflict.
type ConcurrencyError struct {
	StreamID        string
	ExpectedVersion int64
	ActualVersion   int64
}

// Error returns the error message.
func (e *ConcurrencyError) Error() string {
	return fmt.Sprintf("mink: concurrency conflict on stream %q: expected version %d, actual version %d",
		e.StreamID, e.ExpectedVersion, e.ActualVersion)
}

// Is reports whether this error matches the target error.
func (e *ConcurrencyError) Is(target error) bool {
	return target == ErrConcurrencyConflict || target == adapters.ErrConcurrencyConflict
}

// Unwrap returns the underlying error for errors.Unwrap().
func (e *ConcurrencyError) Unwrap() error {
	return ErrConcurrencyConflict
}

// NewConcurrencyError creates a new ConcurrencyError.
func NewConcurrencyError(streamID string, expected, actual int64) *ConcurrencyError {
	return &ConcurrencyError{
		StreamID:        streamID,
		ExpectedVersion: expected,
		ActualVersion:   actual,
	}
}

// StreamNotFoundError provides detailed information about a missing stream.
type StreamNotFoundError struct {
	StreamID string
}

// Error returns the error message.
func (e *StreamNotFoundError) Error() string {
	return fmt.Sprintf("mink: stream %q not found", e.StreamID)
}

// Is reports whether this error matches the target error.
func (e *StreamNotFoundError) Is(target error) bool {
	return target == ErrStreamNotFound || target == adapters.ErrStreamNotFound
}

// Unwrap returns the underlying error for errors.Unwrap().
func (e *StreamNotFoundError) Unwrap() error {
	return ErrStreamNotFound
}

// NewStreamNotFoundError creates a new StreamNotFoundError.
func NewStreamNotFoundError(streamID string) *StreamNotFoundError {
	return &StreamNotFoundError{StreamID: streamID}
}

// SerializationError provides detailed information about a serialization failure.
type SerializationError struct {
	EventType string
	Operation string // "serialize" or "deserialize"
	Cause     error
}

// Error returns the error message.
func (e *SerializationError) Error() string {
	return fmt.Sprintf("mink: failed to %s event type %q: %v",
		e.Operation, e.EventType, e.Cause)
}

// Is reports whether this error matches the target error.
func (e *SerializationError) Is(target error) bool {
	return target == ErrSerializationFailed
}

// Unwrap returns the underlying cause for errors.Unwrap().
func (e *SerializationError) Unwrap() error {
	return e.Cause
}

// NewSerializationError creates a new SerializationError.
func NewSerializationError(eventType, operation string, cause error) *SerializationError {
	return &SerializationError{
		EventType: eventType,
		Operation: operation,
		Cause:     cause,
	}
}

// EventTypeNotRegisteredError provides detailed information about an unregistered event type.
type EventTypeNotRegisteredError struct {
	EventType string
}

// Error returns the error message.
func (e *EventTypeNotRegisteredError) Error() string {
	return fmt.Sprintf("mink: event type %q not registered", e.EventType)
}

// Is reports whether this error matches the target error.
func (e *EventTypeNotRegisteredError) Is(target error) bool {
	return target == ErrEventTypeNotRegistered
}

// Unwrap returns the underlying error for errors.Unwrap().
func (e *EventTypeNotRegisteredError) Unwrap() error {
	return ErrEventTypeNotRegistered
}

// NewEventTypeNotRegisteredError creates a new EventTypeNotRegisteredError.
func NewEventTypeNotRegisteredError(eventType string) *EventTypeNotRegisteredError {
	return &EventTypeNotRegisteredError{EventType: eventType}
}

// HandlerNotFoundError provides detailed information about a missing handler.
type HandlerNotFoundError struct {
	CommandType string
}

// Error returns the error message.
func (e *HandlerNotFoundError) Error() string {
	return fmt.Sprintf("mink: no handler registered for command type %q", e.CommandType)
}

// Is reports whether this error matches the target error.
func (e *HandlerNotFoundError) Is(target error) bool {
	return target == ErrHandlerNotFound
}

// Unwrap returns the underlying error for errors.Unwrap().
func (e *HandlerNotFoundError) Unwrap() error {
	return ErrHandlerNotFound
}

// NewHandlerNotFoundError creates a new HandlerNotFoundError.
func NewHandlerNotFoundError(cmdType string) *HandlerNotFoundError {
	return &HandlerNotFoundError{CommandType: cmdType}
}

// PanicError provides detailed information about a handler panic.
type PanicError struct {
	CommandType string
	// Value is the recovered panic value as recorded by RecoveryMiddleware.
	//
	// By default it holds PanicValueSummary(r): a string naming the panic value's
	// dynamic type and, for a Go runtime error, its message — never the panic
	// value itself. Handlers routinely panic with the command, the aggregate, an
	// event, or a message formatted from one of them, and the summary keeps that
	// payload out of error values, logs and crash reports. The raw recovered
	// value is kept here only when RecoveryMiddleware is configured with
	// WithPanicValueCapture().
	Value interface{}
	Stack string
	// CommandData contains a sanitized JSON representation of the command for debugging.
	// Sensitive fields should be masked by the caller before setting this field.
	CommandData string

	// summary is the payload-safe rendering of Value that Error() prints when
	// Value holds the raw recovered value (WithPanicValueCapture).
	summary string
}

// Error returns the error message. It never prints more than the payload-safe
// summary of the panic value (see PanicValueSummary): a string Value is printed
// as given — by default it already is that summary — and any other Value is
// reduced to its summary, so a PanicError built from a raw struct, error or
// other payload-bearing value does not render that payload.
func (e *PanicError) Error() string {
	return fmt.Sprintf("mink: handler panicked while processing %q: %s", e.CommandType, e.valueSummary())
}

// valueSummary returns the payload-safe text Error() prints for Value.
func (e *PanicError) valueSummary() string {
	if e.summary != "" {
		return e.summary
	}
	if s, ok := e.Value.(string); ok {
		return s
	}
	return PanicValueSummary(e.Value)
}

// Is reports whether this error matches the target error.
func (e *PanicError) Is(target error) bool {
	return target == ErrHandlerPanicked
}

// Unwrap returns the underlying error for errors.Unwrap().
func (e *PanicError) Unwrap() error {
	return ErrHandlerPanicked
}

// NewPanicError creates a new PanicError. It stores value as given; pass
// PanicValueSummary(value) to keep a payload-bearing panic value out of the error.
func NewPanicError(cmdType string, value interface{}, stack string) *PanicError {
	return &PanicError{
		CommandType: cmdType,
		Value:       value,
		Stack:       stack,
	}
}

// NewPanicErrorWithCommand creates a new PanicError with command data for debugging.
// The commandData should be a sanitized representation of the command (sensitive fields masked).
// Like NewPanicError it stores value as given; see PanicValueSummary.
func NewPanicErrorWithCommand(cmdType string, value interface{}, stack string, commandData string) *PanicError {
	return &PanicError{
		CommandType: cmdType,
		Value:       value,
		Stack:       stack,
		CommandData: commandData,
	}
}

// PanicValueSummary returns a payload-safe description of a recovered panic
// value, suitable for error messages and logs.
//
// For a Go runtime error — a runtime.Error whose type is declared in package
// runtime, such as a nil dereference, an index out of range or a failed type
// assertion — it returns the error's type and message, which carry no user data
// and are essential for debugging. For any other value, strings included, it
// returns only the value's dynamic type, e.g. "redacted panic value of type
// *main.Order": a string panic is often a message formatted from the command,
// the event or its data. A runtime.Error implemented outside package runtime is
// treated like any other value, because its message is under the application's
// control and may embed a payload.
//
// It never panics itself, so it is safe to call from inside a deferred
// recover. A typed nil pointer — panic((*runtime.TypeAssertionError)(nil)) —
// is reported as its type followed by "(nil)" without its Error method being
// called, and a runtime error whose Error method panics falls back to the
// type-only summary.
//
// RecoveryMiddleware, the projection engine and the upcaster chain apply it to
// every recovered panic, so a handler, projection or upcaster that panics with
// the payload it was processing never copies that payload into an error or a
// log. Applications that recover panics themselves can use it the same way.
func PanicValueSummary(v interface{}) string {
	if v == nil {
		return "nil panic value"
	}
	if rv := reflect.ValueOf(v); rv.Kind() == reflect.Pointer && rv.IsNil() {
		// Calling Error() on a typed nil pointer would panic again inside the
		// recovery path; the type alone is the whole summary.
		return fmt.Sprintf("redacted panic value of type %T (nil)", v)
	}
	if re, ok := v.(runtime.Error); ok && isRuntimePackageType(reflect.TypeOf(v)) {
		if msg, ok := safeErrorMessage(re); ok {
			return fmt.Sprintf("%T: %s", v, msg)
		}
	}
	return fmt.Sprintf("redacted panic value of type %T", v)
}

// safeErrorMessage returns the message when err can be formatted safely.
func safeErrorMessage(err error) (msg string, ok bool) {
	// On Windows a hardware fault can terminate the process before recover
	// runs. Avoid nil receivers and the missing type descriptors of a
	// zero TypeAssertionError. Real failed assertions still carry a message.
	if isNilValue(err) {
		return "", false
	}
	if assertion, ok := err.(*runtime.TypeAssertionError); ok && *assertion == (runtime.TypeAssertionError{}) {
		return "", false
	}
	defer func() {
		if recover() != nil {
			msg, ok = "", false
		}
	}()
	return err.Error(), true
}

// isRuntimePackageType reports whether t, or the type it points to, is declared
// in the Go runtime package.
func isRuntimePackageType(t reflect.Type) bool {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t.PkgPath() == "runtime"
}

// Projection-related errors

var (
	// ErrNilProjection indicates a nil projection was passed.
	ErrNilProjection = errors.New("mink: nil projection")

	// ErrEmptyProjectionName indicates a projection has no name.
	ErrEmptyProjectionName = errors.New("mink: projection name is required")

	// ErrProjectionNotFound indicates the requested projection does not exist.
	ErrProjectionNotFound = errors.New("mink: projection not found")

	// ErrProjectionAlreadyRegistered indicates a projection with the same name is already registered.
	ErrProjectionAlreadyRegistered = errors.New("mink: projection already registered")

	// ErrProjectionEngineAlreadyRunning indicates the projection engine is already running.
	ErrProjectionEngineAlreadyRunning = errors.New("mink: projection engine already running")

	// ErrProjectionEngineStopped indicates the projection engine has been stopped.
	ErrProjectionEngineStopped = errors.New("mink: projection engine stopped")

	// ErrNoCheckpointStore indicates no checkpoint store was configured.
	ErrNoCheckpointStore = errors.New("mink: checkpoint store is required")

	// ErrNotImplemented indicates a method is not implemented.
	ErrNotImplemented = errors.New("mink: not implemented")

	// ErrProjectionFailed indicates a projection failed to process an event.
	ErrProjectionFailed = errors.New("mink: projection failed")

	// ErrTransient marks an error as a transient (retryable) infrastructure failure —
	// e.g. a dropped database connection or a mid-failover read — as opposed to a
	// deterministic "poison" failure that will never succeed on replay. A projection's
	// Apply/ApplyBatch may wrap an infrastructure error with it
	// (fmt.Errorf("...: %w", mink.ErrTransient)) to request retry independently of the
	// poison budget; DefaultErrorClassifier honors it via errors.Is. It carries no
	// behavior on its own — an AsyncOptions.ErrorClassifier must be configured for it to
	// take effect.
	ErrTransient = errors.New("mink: transient error")
)

// Retryable is an error that can declare itself retryable. DefaultErrorClassifier
// classifies an error whose Unwrap chain implements Retryable and returns true as
// ErrorClassTransient. It mirrors the net.Error "Temporary() bool" idiom, but is
// exported so callers can mark their own errors without depending on the net package.
type Retryable interface {
	Retryable() bool
}

// ProjectionError provides detailed information about a projection failure.
type ProjectionError struct {
	ProjectionName string
	EventType      string
	Position       uint64
	Cause          error
}

// Error returns the error message.
func (e *ProjectionError) Error() string {
	return fmt.Sprintf("mink: projection %q failed at position %d processing event %q: %v",
		e.ProjectionName, e.Position, e.EventType, e.Cause)
}

// Is reports whether this error matches the target error.
func (e *ProjectionError) Is(target error) bool {
	return target == ErrProjectionFailed
}

// Unwrap returns the underlying cause for errors.Unwrap().
func (e *ProjectionError) Unwrap() error {
	return e.Cause
}

// NewProjectionError creates a new ProjectionError.
func NewProjectionError(projectionName, eventType string, position uint64, cause error) *ProjectionError {
	return &ProjectionError{
		ProjectionName: projectionName,
		EventType:      eventType,
		Position:       position,
		Cause:          cause,
	}
}

// UnregisteredEventTypeError reports an event type encountered during aggregate replay
// (LoadAggregate) that is not registered with the serializer, so it deserialized to the
// map fallback and the aggregate's ApplyEvent could not apply it — the event would be
// silently dropped from the rebuilt state. Register the type (RegisterEvents /
// RegisterAggregateEvents) or use WithStrictReplay to fail fast. errors.Is(err,
// ErrUnregisteredEventType) holds.
type UnregisteredEventTypeError struct {
	StreamID  string
	EventType string
	Version   int64
}

// Error returns the error message.
func (e *UnregisteredEventTypeError) Error() string {
	return fmt.Sprintf("mink: unregistered event type %q on stream %q at version %d — the aggregate cannot apply it (register it via RegisterEvents/RegisterAggregateEvents); replay would silently drop it from state", e.EventType, e.StreamID, e.Version)
}

// Is reports whether this error matches the target error.
func (e *UnregisteredEventTypeError) Is(target error) bool {
	return target == ErrUnregisteredEventType
}

// Unwrap returns the sentinel this error wraps, so errors.Is/errors.As traverse the chain.
func (e *UnregisteredEventTypeError) Unwrap() error {
	return ErrUnregisteredEventType
}
