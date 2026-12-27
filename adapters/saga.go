package adapters

import (
	"context"
	"time"
)

// SagaNotFoundError provides detailed information about a missing saga.
type SagaNotFoundError struct {
	SagaID        string
	CorrelationID string
}

// Error returns the error message.
func (e *SagaNotFoundError) Error() string {
	if e.SagaID != "" {
		return "mink: saga not found: " + e.SagaID
	}
	return "mink: saga not found with correlation ID: " + e.CorrelationID
}

// Is reports whether this error matches the target error.
func (e *SagaNotFoundError) Is(target error) bool {
	return target == ErrSagaNotFound
}

// Unwrap returns the underlying error for errors.Unwrap().
func (e *SagaNotFoundError) Unwrap() error {
	return ErrSagaNotFound
}

// SagaStatus represents the current status of a saga.
type SagaStatus int

const (
	// SagaStatusStarted indicates the saga has started but not completed.
	SagaStatusStarted SagaStatus = iota

	// SagaStatusRunning indicates the saga is actively processing.
	SagaStatusRunning

	// SagaStatusCompleted indicates the saga completed successfully.
	SagaStatusCompleted

	// SagaStatusFailed indicates the saga failed without compensation.
	SagaStatusFailed

	// SagaStatusCompensating indicates the saga is executing compensating actions.
	SagaStatusCompensating

	// SagaStatusCompensated indicates the saga has been compensated after failure.
	SagaStatusCompensated

	// SagaStatusCompensationFailed indicates compensation failed (partial rollback).
	SagaStatusCompensationFailed
)

// String returns the string representation of the saga status.
func (s SagaStatus) String() string {
	switch s {
	case SagaStatusStarted:
		return "started"
	case SagaStatusRunning:
		return "running"
	case SagaStatusCompleted:
		return "completed"
	case SagaStatusFailed:
		return "failed"
	case SagaStatusCompensating:
		return "compensating"
	case SagaStatusCompensated:
		return "compensated"
	case SagaStatusCompensationFailed:
		return "compensation_failed"
	default:
		return "unknown"
	}
}

// IsTerminal returns true if the saga status is a terminal state.
func (s SagaStatus) IsTerminal() bool {
	return s == SagaStatusCompleted || s == SagaStatusFailed || s == SagaStatusCompensated || s == SagaStatusCompensationFailed
}

// IsRetryable returns true if a saga in this status can be safely re-driven
// forward by an operator (see mink.SagaManager.RetrySaga). These are exactly the
// settled-but-unsuccessful states — Failed, Compensated, and CompensationFailed:
// a Failed saga never compensated, a Compensated saga rolled back to a clean
// state, and a CompensationFailed saga is stuck after a partial rollback and can
// only be recovered by re-driving. It deliberately excludes:
//   - Completed  — terminal success; re-running would repeat non-idempotent work
//   - Started / Running — in-flight; owned by the event loop / timeout sweep
//   - Compensating — a rollback is in progress; owned by the loop / sweep
//
// It is the retry counterpart of IsTerminal: every retryable status is terminal,
// but Completed is terminal yet not retryable.
func (s SagaStatus) IsRetryable() bool {
	return s == SagaStatusFailed || s == SagaStatusCompensated || s == SagaStatusCompensationFailed
}

// SagaStepStatus represents the status of a saga step.
type SagaStepStatus int

const (
	// SagaStepPending indicates the step has not started.
	SagaStepPending SagaStepStatus = iota

	// SagaStepRunning indicates the step is in progress.
	SagaStepRunning

	// SagaStepCompleted indicates the step completed successfully.
	SagaStepCompleted

	// SagaStepFailed indicates the step failed.
	SagaStepFailed

	// SagaStepCompensated indicates the step was compensated.
	SagaStepCompensated
)

// String returns the string representation of the step status.
func (s SagaStepStatus) String() string {
	switch s {
	case SagaStepPending:
		return "pending"
	case SagaStepRunning:
		return "running"
	case SagaStepCompleted:
		return "completed"
	case SagaStepFailed:
		return "failed"
	case SagaStepCompensated:
		return "compensated"
	default:
		return "unknown"
	}
}

// SagaStep represents a single step in a saga.
type SagaStep struct {
	// Name is the human-readable name of the step.
	Name string `json:"name"`

	// Index is the step number (0-based).
	Index int `json:"index"`

	// Status is the current status of this step.
	Status SagaStepStatus `json:"status"`

	// Command is the command that was executed for this step.
	Command string `json:"command,omitempty"`

	// CompletedAt is when this step completed.
	CompletedAt *time.Time `json:"completedAt,omitempty"`

	// Error contains any error message if the step failed.
	Error string `json:"error,omitempty"`
}

// SagaState represents the persisted state of a saga.
// This is the data structure stored by the SagaStore.
type SagaState struct {
	// ID is the unique saga identifier.
	ID string `json:"id"`

	// Type is the saga type.
	Type string `json:"type"`

	// CorrelationID links this saga to related events/commands.
	CorrelationID string `json:"correlationId,omitempty"`

	// Status is the current saga status.
	Status SagaStatus `json:"status"`

	// CurrentStep is the current step number.
	CurrentStep int `json:"currentStep"`

	// Data contains the saga's internal state.
	Data map[string]interface{} `json:"data,omitempty"`

	// ProcessedEvents contains event keys that have been processed by this saga.
	// This is used internally by the SagaManager for idempotency tracking and
	// should not be modified directly by saga implementations.
	// Each entry is formatted as "eventID:globalPosition".
	ProcessedEvents []string `json:"processedEvents,omitempty"`

	// Steps contains the history of executed steps.
	Steps []SagaStep `json:"steps,omitempty"`

	// StartedAt is when the saga started.
	StartedAt time.Time `json:"startedAt"`

	// UpdatedAt is when the saga was last updated.
	UpdatedAt time.Time `json:"updatedAt"`

	// CompletedAt is when the saga completed (nil if not completed).
	CompletedAt *time.Time `json:"completedAt,omitempty"`

	// FailureReason contains the error message if the saga failed.
	FailureReason string `json:"failureReason,omitempty"`

	// Version for optimistic concurrency control.
	// Version 0 indicates a new saga that has not been saved yet.
	// After each successful save, the version is incremented by 1.
	// When updating an existing saga, the version must match the current
	// stored version; otherwise, ErrConcurrencyConflict is returned.
	Version int64 `json:"version"`
}

// IsTerminal returns true if the saga is in a terminal state.
func (s *SagaState) IsTerminal() bool {
	return s.Status == SagaStatusCompleted || s.Status == SagaStatusFailed || s.Status == SagaStatusCompensated || s.Status == SagaStatusCompensationFailed
}

// IsRetryable returns true if the saga can be safely re-driven forward by an
// operator (see mink.SagaManager.RetrySaga). It mirrors IsTerminal and delegates
// to SagaStatus.IsRetryable: true for exactly Failed, Compensated, and
// CompensationFailed.
func (s *SagaState) IsRetryable() bool {
	return s.Status.IsRetryable()
}

// SagaStore defines the interface for saga persistence.
type SagaStore interface {
	// Save persists a saga state with optimistic concurrency control.
	//
	// Version semantics:
	//   - Version 0: Creates a new saga. Returns error if saga already exists
	//     (for some implementations).
	//   - Version > 0: Updates an existing saga. The version must match the
	//     current stored version, otherwise ErrConcurrencyConflict is returned.
	//
	// After a successful save, state.Version is incremented to reflect the
	// new version stored in the database.
	Save(ctx context.Context, state *SagaState) error

	// Load retrieves a saga state by ID.
	// Returns ErrSagaNotFound if the saga doesn't exist.
	Load(ctx context.Context, sagaID string) (*SagaState, error)

	// FindByCorrelationID finds a saga by its correlation ID.
	// Returns ErrSagaNotFound if no saga is found.
	FindByCorrelationID(ctx context.Context, correlationID string) (*SagaState, error)

	// FindByType finds all sagas of a given type with the specified status.
	// If statuses is empty, returns sagas of all statuses.
	FindByType(ctx context.Context, sagaType string, statuses ...SagaStatus) ([]*SagaState, error)

	// Delete removes a saga state.
	// Returns ErrSagaNotFound if the saga doesn't exist.
	Delete(ctx context.Context, sagaID string) error

	// Close releases any resources held by the store.
	Close() error
}

// SagaCorrelationTypeFinder is an OPTIONAL SagaStore extension that finds a saga by
// its correlation id AND its saga type. SagaStore.FindByCorrelationID is not scoped
// by type, so when two saga types derive the same correlation id (e.g. both key on
// the order id) a saga of type B can hydrate from — and then overwrite — type A's
// row. Stores SHOULD implement this so a manager can resolve the row that belongs
// to the saga type it is driving.
type SagaCorrelationTypeFinder interface {
	// FindByCorrelationIDAndType returns the most recently started saga whose
	// CorrelationID equals correlationID AND whose Type equals sagaType (both exact
	// matches). It returns an error satisfying errors.Is(err, ErrSagaNotFound) when
	// no such saga exists.
	FindByCorrelationIDAndType(ctx context.Context, correlationID, sagaType string) (*SagaState, error)
}
