// Package adapters provides interfaces for event store backends.
package adapters

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
)

// Sentinel errors for adapter implementations.
// Adapters should return these (or errors that match via errors.Is)
// to enable consistent error handling across different backends.
var (
	// ErrConcurrencyConflict is returned when optimistic concurrency check fails.
	ErrConcurrencyConflict = errors.New("mink: concurrency conflict")

	// ErrStreamNotFound is returned when a stream does not exist.
	ErrStreamNotFound = errors.New("mink: stream not found")

	// ErrEmptyStreamID is returned when an empty stream ID is provided.
	ErrEmptyStreamID = errors.New("mink: stream ID is required")

	// ErrNoEvents is returned when attempting to append zero events.
	ErrNoEvents = errors.New("mink: no events to append")

	// ErrInvalidVersion is returned when an invalid version is specified.
	ErrInvalidVersion = errors.New("mink: invalid version")

	// ErrAdapterClosed is returned when operations are attempted on a closed adapter.
	ErrAdapterClosed = errors.New("mink: adapter is closed")

	// ErrSagaNotFound indicates the requested saga does not exist.
	ErrSagaNotFound = errors.New("mink: saga not found")

	// ErrSagaAlreadyExists indicates a saga with the same ID already exists.
	ErrSagaAlreadyExists = errors.New("mink: saga already exists")

	// ErrNilAggregate indicates a nil aggregate was passed.
	ErrNilAggregate = errors.New("mink: nil aggregate")

	// ErrOutboxMessageNotFound indicates the requested outbox message does not exist.
	ErrOutboxMessageNotFound = errors.New("mink: outbox message not found")

	// ErrNilOutboxStore indicates AppendWithOutbox was given outbox messages but no
	// OutboxStore to schedule them into.
	ErrNilOutboxStore = errors.New("mink: nil outbox store")

	// ErrNilAuditEntry is returned by AuditStore.Append when the entry is nil.
	ErrNilAuditEntry = errors.New("mink: nil audit entry")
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

// Metadata contains event context for tracing and multi-tenancy.
// These fields are preserved across serialization and can be used
// for correlation, audit trails, and multi-tenant isolation.
type Metadata struct {
	// CorrelationID links related events across services.
	CorrelationID string `json:"correlationId,omitempty"`

	// CausationID identifies the event that caused this event.
	CausationID string `json:"causationId,omitempty"`

	// UserID identifies who triggered this event.
	UserID string `json:"userId,omitempty"`

	// TenantID for multi-tenant applications.
	TenantID string `json:"tenantId,omitempty"`

	// Custom holds any additional metadata.
	Custom map[string]string `json:"custom,omitempty"`
}

// StoredEvent represents a persisted event with its storage metadata.
// This is returned when loading events from the store.
type StoredEvent struct {
	// ID is the unique event identifier.
	ID string

	// StreamID is the stream this event belongs to.
	StreamID string

	// Type is the event type identifier.
	Type string

	// Data is the serialized event payload.
	Data []byte

	// Metadata contains contextual information.
	Metadata Metadata

	// Version is the position within the stream (1-based).
	Version int64

	// GlobalPosition is the global ordering position across all streams.
	GlobalPosition uint64

	// Timestamp is when the event was stored.
	Timestamp time.Time
}

// StreamInfo contains metadata about an event stream.
type StreamInfo struct {
	// StreamID is the stream identifier.
	StreamID string

	// Category is the aggregate type (first part of stream ID).
	Category string

	// Version is the current stream version.
	Version int64

	// EventCount is the number of events in the stream.
	EventCount int64

	// CreatedAt is when the first event was stored.
	CreatedAt time.Time

	// UpdatedAt is when the last event was stored.
	UpdatedAt time.Time
}

// EventRecord represents an event to be appended to a stream.
// This is the adapter-level representation of an event.
type EventRecord struct {
	// Type is the event type identifier.
	Type string

	// Data is the serialized event payload.
	Data []byte

	// Metadata contains optional contextual information.
	Metadata Metadata
}

// EventStoreAdapter is the interface that database adapters must implement.
// It provides the low-level operations for persisting and retrieving events.
type EventStoreAdapter interface {
	// Append stores events to the specified stream with optimistic concurrency control.
	// expectedVersion specifies the expected current version of the stream:
	//   - AnyVersion (-1): Skip version check
	//   - NoStream (0): Stream must not exist
	//   - StreamExists (-2): Stream must exist
	//   - Any positive number: Stream must be at this exact version
	// Returns the stored events with their assigned positions, or an error.
	Append(ctx context.Context, streamID string, events []EventRecord, expectedVersion int64) ([]StoredEvent, error)

	// Load retrieves all events from a stream starting from the specified version.
	// Use fromVersion=0 to load all events.
	Load(ctx context.Context, streamID string, fromVersion int64) ([]StoredEvent, error)

	// GetStreamInfo returns metadata about a stream.
	// Returns ErrStreamNotFound if the stream does not exist.
	GetStreamInfo(ctx context.Context, streamID string) (*StreamInfo, error)

	// GetLastPosition returns the global position of the last stored event.
	// Returns 0 if no events exist.
	GetLastPosition(ctx context.Context) (uint64, error)

	// Initialize sets up the required database schema.
	// This should be called once during application startup.
	Initialize(ctx context.Context) error

	// Close releases any resources held by the adapter.
	Close() error
}

// SubscriptionOptions configures subscription behavior.
// Adapters may support additional options beyond these common ones.
type SubscriptionOptions struct {
	// BufferSize is the size of the event channel buffer.
	// Default: 100
	BufferSize int

	// PollInterval is how often to poll for new events (for polling-based adapters).
	// Default: 100ms
	PollInterval time.Duration

	// OnError is called when an error occurs during subscription.
	// If nil, errors may be logged or silently retried depending on the adapter.
	OnError func(err error)
}

// SubscriptionAdapter provides event subscription capabilities.
// Adapters may optionally implement this interface for real-time event streaming.
type SubscriptionAdapter interface {
	// LoadFromPosition loads events starting from a global position.
	// This is used by projection engines to catch up on historical events.
	LoadFromPosition(ctx context.Context, fromPosition uint64, limit int) ([]StoredEvent, error)

	// SubscribeAll subscribes to all events across all streams.
	// Events are delivered starting from the specified global position.
	// Optional SubscriptionOptions can be provided to configure behavior.
	SubscribeAll(ctx context.Context, fromPosition uint64, opts ...SubscriptionOptions) (<-chan StoredEvent, error)

	// SubscribeStream subscribes to events from a specific stream.
	// Events are delivered starting from the specified version.
	// Optional SubscriptionOptions can be provided to configure behavior.
	SubscribeStream(ctx context.Context, streamID string, fromVersion int64, opts ...SubscriptionOptions) (<-chan StoredEvent, error)

	// SubscribeCategory subscribes to all events from streams in a category.
	// Events are delivered starting from the specified global position.
	// Optional SubscriptionOptions can be provided to configure behavior.
	SubscribeCategory(ctx context.Context, category string, fromPosition uint64, opts ...SubscriptionOptions) (<-chan StoredEvent, error)
}

// FeedFilter narrows a filtered load-from-position read to events matching indexed
// columns only. Every field is optional; a zero-value FeedFilter selects all events
// (identical to an unfiltered LoadFromPosition). Fields AND-compose; a multi-valued
// field is an OR/IN set.
//
// Only columns the event store indexes are exposed: event type (idx_events_type),
// and exact stream id / stream category (idx_events_stream). There is deliberately
// no metadata/tenant or payload axis — filtering the raw feed by unindexed criteria
// belongs in a read-model projection, not here. Keeping it indexed-only makes the
// filtered read a bounded introspection primitive rather than an ad-hoc query engine
// over the event log.
type FeedFilter struct {
	// EventTypes matches events whose type is any of these (event_type IN (...)).
	EventTypes []string

	// StreamIDs matches events whose stream id is exactly any of these
	// (stream_id IN (...)).
	StreamIDs []string

	// Category matches events whose stream belongs to this category, i.e. whose
	// stream id has the "<Category>-" prefix (stream_id LIKE '<Category>-%'),
	// escaped like SubscribeCategory so metacharacters do not over-match.
	Category string
}

// CategoryStreamPrefix returns the stream-id prefix shared by every stream in a
// category: a stream belongs to category iff its id begins with this prefix. It is the
// single source of truth for the category feed-filter predicate across backends — the
// in-memory FeedFilter.Matches and the PostgreSQL LIKE builder both derive from it — so
// the two cannot drift on how a category maps to stream ids.
func CategoryStreamPrefix(category string) string {
	return category + "-"
}

// IsEmpty reports whether the filter imposes no predicate (selects every event).
func (f FeedFilter) IsEmpty() bool {
	return len(f.EventTypes) == 0 && len(f.StreamIDs) == 0 && f.Category == ""
}

// Matches reports whether ev satisfies the filter. Adapters that filter in memory
// use this; the SQL adapter encodes the same predicate in its WHERE clause. Axes
// AND-compose; a multi-valued axis matches any member. An empty filter matches all.
func (f FeedFilter) Matches(ev StoredEvent) bool {
	if len(f.EventTypes) > 0 && !slices.Contains(f.EventTypes, ev.Type) {
		return false
	}
	if len(f.StreamIDs) > 0 && !slices.Contains(f.StreamIDs, ev.StreamID) {
		return false
	}
	if f.Category != "" && !strings.HasPrefix(ev.StreamID, CategoryStreamPrefix(f.Category)) {
		return false
	}
	return true
}

// FilteredFeedAdapter is an optional adapter capability: a filtered variant of the
// load-from-position read that pushes FeedFilter predicates down to storage instead
// of returning the whole feed. Adapters that can serve indexed feed filtering
// implement it; EventStore detects it via a type assertion and otherwise returns
// ErrFilteredFeedNotSupported. Intended for introspection / ops / migration reads of
// the raw log, not application read paths (project a read model for those).
type FilteredFeedAdapter interface {
	// LoadFromPositionFiltered loads events with global_position > fromPosition that
	// match filter, ordered by ascending global_position, up to limit. An empty
	// filter behaves identically to LoadFromPosition.
	LoadFromPositionFiltered(ctx context.Context, fromPosition uint64, limit int, filter FeedFilter) ([]StoredEvent, error)
}

// EventRewriteAdapter is an optional adapter capability: it replaces the data and
// metadata of a single already-stored event, addressed by (streamID, version),
// preserving every other column (id, type, global position, timestamp). This is the
// in-place, data-governance write an append-only store otherwise disallows — a narrow,
// opt-in exception to the append-only invariant, used only by
// EventStore.ReEncryptStreamInPlace to bring historical events under the current
// field-encryption scheme. Only the at-rest encoding changes (ciphertext for plaintext);
// the decrypted content is unchanged. (Contrast retention RedactFields, which never
// rewrites the log; it runs a caller-supplied hook against read models.) EventStore
// detects it via a type assertion and otherwise returns ErrRewriteNotSupported, so
// adapters that do not implement it are unaffected.
type EventRewriteAdapter interface {
	// RewriteEventData replaces the data and metadata of the event at
	// (streamID, version). It MUST return an error if no such event exists, rather
	// than inserting or silently no-oping.
	RewriteEventData(ctx context.Context, streamID string, version int64, data []byte, metadata Metadata) error
}

// SnapshotAdapter stores aggregate snapshots for faster loading.
type SnapshotAdapter interface {
	// SaveSnapshot stores a snapshot for the given stream.
	SaveSnapshot(ctx context.Context, streamID string, version int64, data []byte) error

	// LoadSnapshot retrieves the latest snapshot for the given stream.
	// Returns nil, nil if no snapshot exists.
	LoadSnapshot(ctx context.Context, streamID string) (*SnapshotRecord, error)

	// DeleteSnapshot removes the snapshot for the given stream.
	DeleteSnapshot(ctx context.Context, streamID string) error
}

// SnapshotRecord represents a stored aggregate snapshot.
type SnapshotRecord struct {
	// StreamID is the stream identifier.
	StreamID string

	// Version is the aggregate version at the time of the snapshot.
	Version int64

	// Data is the serialized snapshot payload.
	Data []byte
}

// TransactionalAdapter provides transaction support.
// Adapters may optionally implement this for atomic operations.
type TransactionalAdapter interface {
	// BeginTx starts a new transaction.
	BeginTx(ctx context.Context) (Transaction, error)
}

// Transaction represents a database transaction.
type Transaction interface {
	// Commit commits the transaction.
	Commit() error

	// Rollback aborts the transaction.
	Rollback() error

	// Adapter returns an adapter that operates within this transaction.
	Adapter() EventStoreAdapter
}

// CheckpointAdapter manages projection checkpoints.
type CheckpointAdapter interface {
	// GetCheckpoint returns the last processed position for a projection.
	// Returns 0 if no checkpoint exists.
	GetCheckpoint(ctx context.Context, projectionName string) (uint64, error)

	// SetCheckpoint stores the last processed position for a projection.
	SetCheckpoint(ctx context.Context, projectionName string, position uint64) error
}

// HealthChecker provides health check capabilities.
type HealthChecker interface {
	// Ping checks if the adapter can connect to its backend.
	Ping(ctx context.Context) error
}

// Migrator provides schema migration capabilities.
type Migrator interface {
	// Migrate runs pending database migrations.
	Migrate(ctx context.Context) error

	// MigrationVersion returns the current migration version.
	MigrationVersion(ctx context.Context) (int, error)
}

// JSONDataAdapter is an optional interface an EventStoreAdapter implements to
// declare that it persists event data in a JSON/JSONB column, and therefore
// requires a serializer whose output is valid JSON text.
//
// mink.New consults it at construction time: pairing such an adapter with a
// binary serializer (e.g. serializer/msgpack or serializer/protobuf) is
// rejected up front with an actionable error, instead of letting the first
// Append fail deep in the driver with a cryptic "invalid input syntax for type
// json". An adapter that does not implement this interface (or returns false)
// imposes no constraint and accepts any serializer.
type JSONDataAdapter interface {
	// RequiresJSONData reports whether the adapter stores event data as JSON
	// text (e.g. a PostgreSQL JSONB column) and so cannot accept binary payloads.
	RequiresJSONData() bool
}

// IdempotencyStore tracks processed commands to prevent duplicate processing.
// Adapters may implement this to support command idempotency.
type IdempotencyStore interface {
	// Exists checks if a command with the given key was already processed.
	Exists(ctx context.Context, key string) (bool, error)

	// Store records that a command was processed.
	Store(ctx context.Context, record *IdempotencyRecord) error

	// StoreIfAbsent atomically stores the record only if its key is not already
	// present, returning true if stored and false if the key already existed.
	// This is the primitive used to reserve a key before processing so concurrent
	// duplicate commands cannot both execute.
	StoreIfAbsent(ctx context.Context, record *IdempotencyRecord) (bool, error)

	// Get retrieves the idempotency record for a key.
	// Returns nil, nil if the key doesn't exist.
	Get(ctx context.Context, key string) (*IdempotencyRecord, error)

	// Delete removes an idempotency record.
	Delete(ctx context.Context, key string) error

	// Cleanup removes expired records.
	Cleanup(ctx context.Context, olderThan time.Duration) (int64, error)
}

// IdempotencyRecord stores information about a processed command.
type IdempotencyRecord struct {
	// Key is the idempotency key.
	Key string `json:"key"`

	// CommandType is the type of the processed command.
	CommandType string `json:"commandType"`

	// AggregateID is the ID of the affected aggregate (if any).
	AggregateID string `json:"aggregateId,omitempty"`

	// Version is the aggregate version after processing (if any).
	Version int64 `json:"version,omitempty"`

	// Response contains serialized response data (optional).
	Response []byte `json:"response,omitempty"`

	// Error contains the error message if the command failed.
	Error string `json:"error,omitempty"`

	// Success indicates if the command was processed successfully.
	Success bool `json:"success"`

	// ProcessedAt is when the command was processed.
	ProcessedAt time.Time `json:"processedAt"`

	// ExpiresAt is when the record should expire.
	ExpiresAt time.Time `json:"expiresAt"`
}

// IsExpired returns true if the record has expired.
func (r *IdempotencyRecord) IsExpired() bool {
	return time.Now().After(r.ExpiresAt)
}

// StreamSummary contains summary information about a stream for listing.
type StreamSummary struct {
	// StreamID is the stream identifier.
	StreamID string

	// EventCount is the number of events in the stream.
	EventCount int64

	// LastEventType is the type of the most recent event.
	LastEventType string

	// LastUpdated is when the last event was stored.
	LastUpdated time.Time
}

// ProjectionInfo contains projection status information.
type ProjectionInfo struct {
	// Name is the projection identifier.
	Name string

	// Position is the last processed global position.
	Position int64

	// Status is the projection state (active, paused, etc.).
	Status string

	// UpdatedAt is when the projection was last updated.
	UpdatedAt time.Time
}

// EventStoreStats contains aggregate statistics about the event store.
type EventStoreStats struct {
	// TotalEvents is the total number of events across all streams.
	TotalEvents int64

	// TotalStreams is the number of unique streams.
	TotalStreams int64

	// EventTypes is the number of unique event types.
	EventTypes int64

	// AvgEventsPerStream is the average events per stream.
	AvgEventsPerStream float64

	// TopEventTypes contains the most common event types.
	TopEventTypes []EventTypeCount
}

// EventTypeCount holds an event type and its count.
type EventTypeCount struct {
	// Type is the event type name.
	Type string

	// Count is the number of occurrences.
	Count int64
}

// MigrationInfo contains information about a database migration.
type MigrationInfo struct {
	// Name is the migration identifier.
	Name string

	// AppliedAt is when the migration was applied (zero if pending).
	AppliedAt time.Time

	// Applied indicates if this migration has been run.
	Applied bool
}

// StreamQueryAdapter provides stream inspection capabilities for CLI tools.
// This allows querying streams without direct SQL access.
type StreamQueryAdapter interface {
	// ListStreams returns a list of stream summaries.
	// prefix filters streams by ID prefix (empty string for all).
	// limit caps the number of results (0 for unlimited).
	ListStreams(ctx context.Context, prefix string, limit int) ([]StreamSummary, error)

	// GetStreamEvents returns events from a stream with pagination.
	// fromVersion starts at this version (0 for beginning).
	// limit caps the number of events returned.
	GetStreamEvents(ctx context.Context, streamID string, fromVersion int64, limit int) ([]StoredEvent, error)

	// GetEventStoreStats returns aggregate statistics about the event store.
	GetEventStoreStats(ctx context.Context) (*EventStoreStats, error)
}

// ProjectionQueryAdapter provides projection management capabilities for CLI tools.
type ProjectionQueryAdapter interface {
	// ListProjections returns all registered projections.
	ListProjections(ctx context.Context) ([]ProjectionInfo, error)

	// GetProjection returns information about a specific projection.
	// Returns nil, nil if the projection doesn't exist.
	GetProjection(ctx context.Context, name string) (*ProjectionInfo, error)

	// SetProjectionStatus updates a projection's status (active, paused).
	SetProjectionStatus(ctx context.Context, name string, status string) error

	// ResetProjectionCheckpoint resets a projection's position to 0 for rebuild.
	ResetProjectionCheckpoint(ctx context.Context, name string) error

	// GetTotalEventCount returns the highest global position (for progress display).
	GetTotalEventCount(ctx context.Context) (int64, error)
}

// MigrationAdapter provides migration management capabilities for CLI tools.
type MigrationAdapter interface {
	// GetAppliedMigrations returns the list of applied migration names.
	GetAppliedMigrations(ctx context.Context) ([]string, error)

	// RecordMigration marks a migration as applied.
	RecordMigration(ctx context.Context, name string) error

	// RemoveMigrationRecord removes a migration record (for rollback).
	RemoveMigrationRecord(ctx context.Context, name string) error

	// ExecuteSQL runs arbitrary SQL (for applying migrations).
	ExecuteSQL(ctx context.Context, sql string) error
}

// AtomicMigrationAdapter optionally executes a migration and changes its history
// in one transaction. Each script must leave transaction control to the adapter.
type AtomicMigrationAdapter interface {
	// ApplyMigrationAtomic applies a pending migration and records its name.
	ApplyMigrationAtomic(ctx context.Context, name, script string) error

	// RollbackMigrationAtomic runs the latest migration's down script and removes its record.
	RollbackMigrationAtomic(ctx context.Context, name, script string) error
}

// SchemaProvider generates database-specific schema SQL.
type SchemaProvider interface {
	// GenerateSchema returns the DDL for the event store schema.
	// tableName is the events table name.
	// snapshotTableName is the snapshots table name.
	// outboxTableName is the outbox table name.
	GenerateSchema(projectName, tableName, snapshotTableName, outboxTableName string) string
}

// DiagnosticInfo contains database diagnostic information.
type DiagnosticInfo struct {
	// Version is the database server version (e.g., "PostgreSQL 16.1").
	Version string

	// Connected indicates if the connection is healthy.
	Connected bool

	// Message provides additional status information.
	Message string
}

// SchemaCheckResult contains information about the event store schema.
type SchemaCheckResult struct {
	// TableExists indicates if the events table exists.
	TableExists bool

	// EventCount is the number of events in the store.
	EventCount int64

	// Message provides additional information.
	Message string
}

// ProjectionHealthResult contains projection health information.
type ProjectionHealthResult struct {
	// TotalProjections is the number of registered projections.
	TotalProjections int64

	// ProjectionsBehind is the number of projections that are behind.
	ProjectionsBehind int64

	// MaxPosition is the highest global position in the event store.
	MaxPosition int64

	// Message provides additional information.
	Message string
}

// DiagnosticAdapter provides diagnostic capabilities for CLI tools.
type DiagnosticAdapter interface {
	// Ping checks if the database connection is healthy.
	Ping(ctx context.Context) error

	// GetDiagnosticInfo returns database version and connection status.
	GetDiagnosticInfo(ctx context.Context) (*DiagnosticInfo, error)

	// CheckSchema verifies the event store schema exists.
	CheckSchema(ctx context.Context, tableName string) (*SchemaCheckResult, error)

	// GetProjectionHealth returns projection health status.
	GetProjectionHealth(ctx context.Context) (*ProjectionHealthResult, error)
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

// SubjectSagaPurger is an OPTIONAL SagaStore extension supporting GDPR erasure of a
// data subject's saga state. Sagas copy correlation/business data out of events into
// their own plaintext state, which crypto-shredding the events does NOT reach. A store
// must delete the subject's sagas explicitly. Stores MAY implement it;
// mink.NewSagaSubjectEraser detects support and skips (rather than fails) when absent.
type SubjectSagaPurger interface {
	// DeleteSagasBySubject removes saga states whose CorrelationID equals subjectID and
	// returns the count removed.
	DeleteSagasBySubject(ctx context.Context, subjectID string) (int64, error)
}

// SubjectOutboxPurger is an OPTIONAL OutboxStore extension supporting GDPR erasure of a
// data subject's outbox rows. The default outbox path stores the ENCRYPTED event payload
// (crypto-shredding reaches it), but a route Transform that emits a decrypted/reshaped
// payload leaves an independent plaintext copy — and dead-lettered rows persist. This
// deletes the subject's rows keyed on the producing aggregate's id (AggregateID).
// Stores MAY implement it;
// mink.NewOutboxSubjectEraser detects support and skips (rather than fails) when absent.
type SubjectOutboxPurger interface {
	// DeleteOutboxBySubject removes outbox messages whose AggregateID equals subjectID
	// and returns the count removed.
	DeleteOutboxBySubject(ctx context.Context, subjectID string) (int64, error)
}

// SubjectIdempotencyPurger is an OPTIONAL IdempotencyStore extension supporting GDPR
// erasure of a data subject's idempotency records. Records are keyed by a command hash
// and are TTL-bounded, but the optional Response payload can hold PII. This deletes the
// subject's records by AggregateID. Stores MAY implement it; mink.NewIdempotencySubjectEraser
// detects support and skips (rather than fails) when absent.
type SubjectIdempotencyPurger interface {
	// DeleteIdempotencyBySubject removes idempotency records whose AggregateID equals
	// subjectID and returns the count removed.
	DeleteIdempotencyBySubject(ctx context.Context, subjectID string) (int64, error)
}

// Footprint-aware subject purgers and counters.
//
// The id-equality purgers above (SubjectSagaPurger, SubjectOutboxPurger,
// SubjectIdempotencyPurger, SubjectAuditPurger) match a single column against the
// bare subject id. That is correct only when an application keys its rows by the
// subject id itself. The library-produced rows are NOT keyed that way: the outbox's
// AggregateID column holds the producing STREAM id (e.g. "User-u1", never "u1"), the
// idempotency and audit AggregateID columns hold the aggregate/stream id the command
// targeted, and a saga's CorrelationID is whatever the saga's correlation function
// derived. A purge keyed on the bare subject id therefore silently misses every one
// of those rows.
//
// The footprint-aware interfaces below take an id set derived from the subject's
// RESOLVED footprint — the streams a SubjectResolver found for the subject — so the
// purge reaches the rows the library actually wrote. The id set mink.DataEraser
// (through the built-in mink.New*SubjectEraser erasers) passes to every method below
// is exactly:
//   - the subject id itself, so rows an application keyed by the bare subject id are
//     still reached;
//   - every EXCLUSIVE footprint stream id — a stream whose subject-tagged events all
//     belong to this subject. A stream the subject SHARES with other subjects (one
//     that also carries another subject's tags) is skipped: its rows are neither
//     purged nor counted, because they may belong to someone else;
//   - the aggregate id derived from each exclusive stream (the text after the FIRST
//     '-' of a "Type-id" stream id, e.g. "User-u1" → "u1") ONLY when the eraser is
//     configured with mink.WithDerivedAggregateIDs; by default no derived ids are
//     passed, because an aggregate id is not necessarily unique across aggregate
//     types.
//
// For the saga purger/counter the same id set is passed as the candidate correlation
// ids. The matching counters receive the identical set during verification, so
// mink.DataEraser.Verify proves nothing attributable to that set remains.
//
// Common contract for every method taking an id slice:
//   - an empty (or all-empty-string) slice returns (0, nil) WITHOUT touching the
//     store, so a subject with no footprint is a cheap no-op;
//   - ids are matched EXACTLY (no prefix/LIKE semantics) and are de-duplicated by
//     the store before use, so a repeated id never double-counts;
//   - the returned count is the number of rows removed (or matched, for counters).
//
// Stores MAY implement them; the mink erasers detect support and skip (rather than
// fail) when absent.

// SubjectOutboxFootprintPurger is an OPTIONAL OutboxStore extension that deletes
// outbox messages whose AggregateID is any of aggregateIDs. The outbox's AggregateID
// column holds the producing STREAM id (the stream the event was appended to), so the
// mink eraser passes the footprint id set described above (the subject id plus the
// subject's EXCLUSIVE footprint streams; derived aggregate ids only with
// mink.WithDerivedAggregateIDs) here — the bare subject id alone, as used by
// SubjectOutboxPurger, never matches a library-produced row.
type SubjectOutboxFootprintPurger interface {
	// DeleteOutboxByAggregateIDs removes outbox messages whose AggregateID equals any
	// of aggregateIDs (exact match, de-duplicated) and returns the count removed. An
	// empty slice returns (0, nil) without touching the store.
	DeleteOutboxByAggregateIDs(ctx context.Context, aggregateIDs []string) (int64, error)
}

// SubjectAuditFootprintPurger is an OPTIONAL AuditStore extension that deletes audit
// entries whose AggregateID is any of aggregateIDs. The audit AggregateID is the
// aggregate/stream id the audited command targeted (a STREAM id such as "User-u1"),
// so the mink eraser passes the footprint id set described above (subject id plus
// EXCLUSIVE footprint streams; derived aggregate ids only with
// mink.WithDerivedAggregateIDs) here; it uses SubjectAuditPurger separately for rows
// whose Actor is the subject itself.
type SubjectAuditFootprintPurger interface {
	// DeleteAuditByAggregateIDs removes audit entries whose AggregateID equals any of
	// aggregateIDs (exact match, de-duplicated) and returns the count removed. An
	// empty slice returns (0, nil) without touching the store.
	DeleteAuditByAggregateIDs(ctx context.Context, aggregateIDs []string) (int64, error)
}

// SubjectIdempotencyFootprintPurger is an OPTIONAL IdempotencyStore extension that
// deletes idempotency records whose AggregateID is any of aggregateIDs. The record's
// AggregateID is the aggregate/stream id the command affected (a STREAM id), so the
// mink eraser passes the footprint id set described above (subject id plus EXCLUSIVE
// footprint streams; derived aggregate ids only with mink.WithDerivedAggregateIDs)
// here.
type SubjectIdempotencyFootprintPurger interface {
	// DeleteIdempotencyByAggregateIDs removes idempotency records whose AggregateID
	// equals any of aggregateIDs (exact match, de-duplicated) and returns the count
	// removed. An empty slice returns (0, nil) without touching the store.
	DeleteIdempotencyByAggregateIDs(ctx context.Context, aggregateIDs []string) (int64, error)
}

// SubjectSagaFootprintPurger is an OPTIONAL SagaStore extension that deletes saga
// states whose CorrelationID is any of correlationIDs. A saga's correlation id is
// derived by the saga's correlation function — frequently the subject's stream or
// aggregate id rather than the bare subject id — so the mink eraser passes the
// footprint id set described above as the candidate correlation ids: the subject id,
// the subject's EXCLUSIVE footprint streams and, only with
// mink.WithDerivedAggregateIDs, their derived aggregate ids. Shared streams are never
// passed.
type SubjectSagaFootprintPurger interface {
	// DeleteSagasByCorrelationIDs removes saga states whose CorrelationID equals any
	// of correlationIDs (exact match, de-duplicated) and returns the count removed.
	// An empty slice returns (0, nil) without touching the store.
	DeleteSagasByCorrelationIDs(ctx context.Context, correlationIDs []string) (int64, error)
}

// SubjectOutboxCounter is an OPTIONAL OutboxStore extension that counts outbox
// messages whose AggregateID is any of aggregateIDs (the producing STREAM ids). The
// mink eraser's verification step passes the same footprint id set the purge
// received (see above) to prove no outbox row for it remains after a purge.
type SubjectOutboxCounter interface {
	// CountOutboxByAggregateIDs returns the number of outbox messages whose
	// AggregateID equals any of aggregateIDs (exact match, de-duplicated). An empty
	// slice returns (0, nil) without touching the store.
	CountOutboxByAggregateIDs(ctx context.Context, aggregateIDs []string) (int64, error)
}

// SubjectAuditCounter is an OPTIONAL AuditStore extension that counts the audit
// entries attributable to a subject: rows whose Actor equals subjectID OR whose
// AggregateID equals any of aggregateIDs (the same footprint id set the purge
// received, see above). The mink eraser's verification step uses it to prove the
// audit trail holds nothing attributable to the subject after a purge.
type SubjectAuditCounter interface {
	// CountAuditBySubject returns the number of audit entries whose Actor equals
	// subjectID or whose AggregateID equals any of aggregateIDs (exact match,
	// de-duplicated). An empty subjectID disables the Actor predicate and an empty
	// slice disables the AggregateID predicate; when both are empty it returns
	// (0, nil) without touching the store.
	CountAuditBySubject(ctx context.Context, subjectID string, aggregateIDs []string) (int64, error)
}

// SubjectIdempotencyCounter is an OPTIONAL IdempotencyStore extension that counts
// idempotency records whose AggregateID is any of aggregateIDs (the same footprint
// id set the purge received, see above), for the mink eraser's verification step.
type SubjectIdempotencyCounter interface {
	// CountIdempotencyByAggregateIDs returns the number of idempotency records whose
	// AggregateID equals any of aggregateIDs (exact match, de-duplicated). An empty
	// slice returns (0, nil) without touching the store.
	CountIdempotencyByAggregateIDs(ctx context.Context, aggregateIDs []string) (int64, error)
}

// SubjectSagaCounter is an OPTIONAL SagaStore extension that counts saga states
// whose CorrelationID is any of correlationIDs, for the mink eraser's verification
// step (see SubjectSagaFootprintPurger for how the ids are derived).
type SubjectSagaCounter interface {
	// CountSagasByCorrelationIDs returns the number of saga states whose
	// CorrelationID equals any of correlationIDs (exact match, de-duplicated). An
	// empty slice returns (0, nil) without touching the store.
	CountSagasByCorrelationIDs(ctx context.Context, correlationIDs []string) (int64, error)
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

// OutboxStatus represents the current status of an outbox message.
type OutboxStatus int

const (
	// OutboxPending indicates the message is waiting to be processed.
	OutboxPending OutboxStatus = iota

	// OutboxProcessing indicates the message is currently being processed.
	OutboxProcessing

	// OutboxCompleted indicates the message was successfully published.
	OutboxCompleted

	// OutboxFailed indicates the message failed to publish.
	OutboxFailed

	// OutboxDeadLetter indicates the message exceeded max retry attempts.
	OutboxDeadLetter
)

// String returns the string representation of the outbox status.
func (s OutboxStatus) String() string {
	switch s {
	case OutboxPending:
		return "pending"
	case OutboxProcessing:
		return "processing"
	case OutboxCompleted:
		return "completed"
	case OutboxFailed:
		return "failed"
	case OutboxDeadLetter:
		return "dead_letter"
	default:
		return "unknown"
	}
}

// OutboxMessage represents a message in the transactional outbox.
type OutboxMessage struct {
	// ID is the unique message identifier.
	ID string `json:"id"`

	// AggregateID identifies the aggregate that produced this message.
	AggregateID string `json:"aggregateId"`

	// EventType is the type of event this message carries.
	EventType string `json:"eventType"`

	// Destination specifies where to publish (e.g., "webhook:https://...", "kafka:topic").
	Destination string `json:"destination"`

	// Payload is the serialized message content.
	Payload []byte `json:"payload"`

	// Headers contains additional key-value metadata for the message.
	Headers map[string]string `json:"headers,omitempty"`

	// Status is the current processing status.
	Status OutboxStatus `json:"status"`

	// Attempts is the number of delivery attempts made.
	Attempts int `json:"attempts"`

	// MaxAttempts is the maximum number of delivery attempts allowed.
	MaxAttempts int `json:"maxAttempts"`

	// LastError contains the error from the most recent failed attempt.
	LastError string `json:"lastError,omitempty"`

	// ScheduledAt is when the message was scheduled for delivery.
	ScheduledAt time.Time `json:"scheduledAt"`

	// LastAttemptAt is when the last delivery attempt was made.
	LastAttemptAt *time.Time `json:"lastAttemptAt,omitempty"`

	// ProcessedAt is when the message was successfully delivered.
	ProcessedAt *time.Time `json:"processedAt,omitempty"`

	// CreatedAt is when the message was created.
	CreatedAt time.Time `json:"createdAt"`
}

// OutboxStore defines the interface for outbox message persistence.
type OutboxStore interface {
	// Schedule stores outbox messages for later processing.
	Schedule(ctx context.Context, messages []*OutboxMessage) error

	// ScheduleInTx stores outbox messages within an existing database transaction.
	// The tx parameter is adapter-specific (e.g., *sql.Tx for PostgreSQL).
	// This enables atomic event+outbox writes.
	ScheduleInTx(ctx context.Context, tx interface{}, messages []*OutboxMessage) error

	// FetchPending atomically claims up to limit pending messages for processing.
	// Claimed messages are transitioned to OutboxProcessing status.
	FetchPending(ctx context.Context, limit int) ([]*OutboxMessage, error)

	// MarkCompleted marks messages as successfully delivered.
	MarkCompleted(ctx context.Context, ids []string) error

	// MarkFailed marks a message as failed with an error description.
	MarkFailed(ctx context.Context, id string, lastErr error) error

	// RetryFailed resets eligible failed messages (below maxAttempts) to pending.
	RetryFailed(ctx context.Context, maxAttempts int) (int64, error)

	// ReclaimStale resets messages stuck in OutboxProcessing whose last attempt is
	// older than olderThan back to OutboxPending. This recovers messages orphaned
	// when a processor crashes between claiming and marking a message, preserving
	// at-least-once delivery. Returns the number of messages reclaimed.
	ReclaimStale(ctx context.Context, olderThan time.Duration) (int64, error)

	// MoveToDeadLetter transitions messages that exceeded maxAttempts to dead letter.
	MoveToDeadLetter(ctx context.Context, maxAttempts int) (int64, error)

	// GetDeadLetterMessages retrieves dead-lettered messages.
	GetDeadLetterMessages(ctx context.Context, limit int) ([]*OutboxMessage, error)

	// Cleanup removes old completed messages.
	Cleanup(ctx context.Context, olderThan time.Duration) (int64, error)

	// Initialize sets up the required storage schema.
	Initialize(ctx context.Context) error

	// Close releases any resources held by the store.
	Close() error
}

// OutboxAppender is an optional interface for adapters that support atomically
// appending events and scheduling outbox messages in a single transaction (or,
// for in-process adapters, a single critical section).
//
// The outbox parameter is the OutboxStore the caller has configured (e.g. via
// NewEventStoreWithOutbox). The adapter schedules the messages into THAT store
// within its transaction — transactional adapters call outbox.ScheduleInTx with
// their *sql.Tx so the messages land in the same DB transaction as the events.
// This keeps the atomic path and the caller's configured store consistent (the
// adapter does not write to a private, possibly-divergent outbox).
type OutboxAppender interface {
	AppendWithOutbox(ctx context.Context, streamID string, events []EventRecord, expectedVersion int64, outbox OutboxStore, outboxMessages []*OutboxMessage) ([]StoredEvent, error)
}
