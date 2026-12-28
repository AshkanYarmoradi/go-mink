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

// ConditionalEventRewriteAdapter protects in-place backfills from racing
// payload changes. Adapters implementing only EventRewriteAdapter require
// external coordination with redactions and other in-place writers.
type ConditionalEventRewriteAdapter interface {
	EventRewriteAdapter

	// RewriteEventDataIfMatch atomically replaces data and metadata only
	// while the stored payload still matches expectedData from Load. A
	// missing or changed payload returns ErrConcurrencyConflict. Metadata
	// alone is not part of this comparison.
	RewriteEventDataIfMatch(ctx context.Context, streamID string, version int64, expectedData, data []byte, metadata Metadata) error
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
