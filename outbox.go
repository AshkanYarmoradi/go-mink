package mink

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"go-mink.dev/adapters"
)

// OutboxStatus represents the current status of an outbox message.
type OutboxStatus = adapters.OutboxStatus

// Outbox status constants.
const (
	OutboxPending    = adapters.OutboxPending
	OutboxProcessing = adapters.OutboxProcessing
	OutboxCompleted  = adapters.OutboxCompleted
	OutboxFailed     = adapters.OutboxFailed
	OutboxDeadLetter = adapters.OutboxDeadLetter
)

// OutboxMessage represents a message in the transactional outbox.
type OutboxMessage = adapters.OutboxMessage

// OutboxStore defines the interface for outbox message persistence.
type OutboxStore = adapters.OutboxStore

// FencedOutboxStore protects outbox acknowledgments against stale workers.
type FencedOutboxStore = adapters.FencedOutboxStore

// OutboxClaim identifies the processing attempt that owns an outbox message.
type OutboxClaim = adapters.OutboxClaim

// ErrOutboxClaimLost indicates that a delivery attempt lost ownership.
var ErrOutboxClaimLost = adapters.ErrOutboxClaimLost

// SubjectOutboxPurger is the optional OutboxStore extension for GDPR erasure of a
// subject's outbox rows (see NewOutboxSubjectEraser).
type SubjectOutboxPurger = adapters.SubjectOutboxPurger

// Publisher publishes outbox messages to an external system.
type Publisher interface {
	// Publish sends one or more messages to the external system.
	Publish(ctx context.Context, messages []*OutboxMessage) error

	// Destination returns the destination prefix this publisher handles (e.g., "webhook", "kafka", "sns").
	Destination() string
}

// OutboxRoute defines routing rules for outbox messages.
type OutboxRoute struct {
	// EventTypes is the list of event types this route matches. Empty matches all.
	EventTypes []string

	// Destination is the target (e.g., "webhook:https://example.com/events", "kafka:orders").
	Destination string

	// Transform runs for matching, included events. An error aborts the entire
	// append before any event or message is written.
	// Note: the event parameter is always nil because the outbox operates on raw serialized data.
	// Use the stored parameter to access stream ID, event type, raw data, and metadata.
	Transform func(event interface{}, stored StoredEvent) ([]byte, error)

	// Filter runs before Transform. Return true to include the event.
	// Note: the event parameter is always nil because the outbox operates on raw serialized data.
	// Use the stored parameter to access stream ID, event type, raw data, and metadata.
	Filter func(event interface{}, stored StoredEvent) bool
}

// matchesEvent returns true if this route matches the given event type.
func (r *OutboxRoute) matchesEvent(eventType string) bool {
	if len(r.EventTypes) == 0 {
		return true
	}
	for _, et := range r.EventTypes {
		if et == eventType {
			return true
		}
	}
	return false
}

// OutboxMetrics collects metrics about outbox processing.
type OutboxMetrics interface {
	RecordMessageProcessed(destination string, success bool)
	RecordMessageFailed(destination string)
	RecordMessageDeadLettered()
	RecordBatchDuration(duration time.Duration)
	RecordPendingMessages(count int64)
}

// noopOutboxMetrics is a no-op implementation of OutboxMetrics.
type noopOutboxMetrics struct{}

func (m *noopOutboxMetrics) RecordMessageProcessed(destination string, success bool) {}
func (m *noopOutboxMetrics) RecordMessageFailed(destination string)                  {}
func (m *noopOutboxMetrics) RecordMessageDeadLettered()                              {}
func (m *noopOutboxMetrics) RecordBatchDuration(duration time.Duration)              {}
func (m *noopOutboxMetrics) RecordPendingMessages(count int64)                       {}

// EventStoreWithOutbox wraps an EventStore to automatically schedule outbox messages
// when events are appended. If the adapter implements OutboxAppender, events and outbox
// messages are written atomically in the same transaction.
type EventStoreWithOutbox struct {
	store       *EventStore
	outbox      OutboxStore
	routes      []OutboxRoute
	logger      Logger
	maxAttempts int
}

// OutboxOption configures an EventStoreWithOutbox.
type OutboxOption func(*EventStoreWithOutbox)

// WithOutboxLogger sets a logger for the outbox wrapper.
func WithOutboxLogger(l Logger) OutboxOption {
	return func(es *EventStoreWithOutbox) {
		es.logger = l
	}
}

// WithOutboxMaxAttempts sets the default max attempts for outbox messages.
func WithOutboxMaxAttempts(n int) OutboxOption {
	return func(es *EventStoreWithOutbox) {
		if n > 0 {
			es.maxAttempts = n
		}
	}
}

// NewEventStoreWithOutbox creates a new EventStoreWithOutbox wrapper.
func NewEventStoreWithOutbox(store *EventStore, outboxStore OutboxStore, routes []OutboxRoute, opts ...OutboxOption) *EventStoreWithOutbox {
	es := &EventStoreWithOutbox{
		store:       store,
		outbox:      outboxStore,
		routes:      routes,
		logger:      &noopLogger{},
		maxAttempts: 5,
	}
	for _, opt := range opts {
		opt(es)
	}
	return es
}

// Store returns the underlying EventStore.
func (es *EventStoreWithOutbox) Store() *EventStore {
	return es.store
}

// OutboxStore returns the underlying OutboxStore.
func (es *EventStoreWithOutbox) OutboxStore() OutboxStore {
	return es.outbox
}

// buildOutboxMessages evaluates all routes before the first write. The
// adapter assigns event IDs, positions and timestamps during the append.
func (es *EventStoreWithOutbox) buildOutboxMessages(streamID string, records []adapters.EventRecord) ([]*OutboxMessage, error) {
	var messages []*OutboxMessage
	for _, rec := range records {
		for _, route := range es.routes {
			if !route.matchesEvent(rec.Type) {
				continue
			}
			msg, err := es.buildMessageForRoute(route, streamID, rec)
			if err != nil {
				return nil, err
			}
			if msg != nil {
				messages = append(messages, msg)
			}
		}
	}
	return messages, nil
}

func (es *EventStoreWithOutbox) buildMessageForRoute(route OutboxRoute, streamID string, rec adapters.EventRecord) (*OutboxMessage, error) {
	// Give callbacks isolated copies. In-place transformations must never
	// change the event to be persisted or the input to another callback.
	partial := func() StoredEvent {
		md := convertMetadataFromAdapter(rec.Metadata)
		md.Custom = maps.Clone(md.Custom)
		return StoredEvent{StreamID: streamID, Type: rec.Type, Data: slices.Clone(rec.Data), Metadata: md}
	}
	if route.Filter != nil && !route.Filter(nil, partial()) {
		return nil, nil
	}

	payload := rec.Data
	if route.Transform != nil {
		transformed, err := route.Transform(nil, partial())
		if err != nil {
			es.logger.Error("Failed to transform outbox payload",
				"eventType", rec.Type, "destination", redactDestination(route.Destination))
			return nil, fmt.Errorf("mink: failed to transform outbox payload for %s: %w", rec.Type, err)
		}
		payload = slices.Clone(transformed)
	}
	return &OutboxMessage{
		AggregateID: streamID,
		EventType:   rec.Type,
		Destination: route.Destination,
		Payload:     payload,
		Headers: map[string]string{
			"stream-id":      streamID,
			"event-type":     rec.Type,
			"correlation-id": rec.Metadata.CorrelationID,
			"causation-id":   rec.Metadata.CausationID,
		},
		Status:      OutboxPending,
		MaxAttempts: es.maxAttempts,
		// Leave timestamps unset for the scheduling store's clock.
	}, nil
}

// Append uses the EventStore.Append pipeline and schedules matching messages.
// A transform error prevents the append. If the adapter lacks OutboxAppender,
// scheduling runs after the append and can fail independently.
func (es *EventStoreWithOutbox) Append(ctx context.Context, streamID string, events []interface{}, opts ...AppendOption) error {
	return es.store.appendEvents(ctx, streamID, events, nil, es, opts...)
}

// SaveAggregate persists uncommitted events and schedules matching messages.
// The aggregate advances once its events commit, even if subsequent scheduling
// on an adapter without OutboxAppender fails.
func (es *EventStoreWithOutbox) SaveAggregate(ctx context.Context, agg Aggregate) error {
	return es.store.saveAggregate(ctx, agg, es)
}

// appendRecords returns messages only when a legacy adapter committed the
// events and the caller must still schedule those messages separately.
func (es *EventStoreWithOutbox) appendRecords(ctx context.Context, streamID string, records []adapters.EventRecord, expected int64) ([]*OutboxMessage, error) {
	messages, err := es.buildOutboxMessages(streamID, records)
	if err != nil {
		return nil, err
	}
	if len(messages) > 0 {
		if err := adapters.ValidateOutboxStore(es.outbox); err != nil {
			return nil, err
		}
		if appender, ok := adapters.Resolve[adapters.OutboxAppender](es.store.adapter); ok {
			_, err := appender.AppendWithOutbox(ctx, streamID, records, expected, es.outbox, messages)
			return nil, err
		}
	}
	if _, err := es.store.adapter.Append(ctx, streamID, records, expected); err != nil {
		return nil, err
	}
	return messages, nil
}

func (es *EventStoreWithOutbox) scheduleAfterCommit(ctx context.Context, messages []*OutboxMessage) error {
	es.logger.Warn("Outbox messages scheduled non-atomically; adapter does not implement OutboxAppender")
	if err := es.outbox.Schedule(ctx, messages); err != nil {
		es.logger.Error("Failed to schedule outbox messages", "error", err)
		return fmt.Errorf("mink: events appended but outbox scheduling failed: %w", err)
	}
	return nil
}
