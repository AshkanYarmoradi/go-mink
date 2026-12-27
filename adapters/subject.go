package adapters

import "context"

// SubjectSagaPurger is an OPTIONAL SagaStore extension supporting GDPR erasure of a
// data subject's saga state. Sagas copy correlation/business data out of events into
// their own plaintext state, which crypto-shredding the events does NOT reach. A store
// must delete the subject's sagas explicitly. This legacy operation requires
// subject-keyed correlations. The built-in eraser uses SubjectSagaFootprintPurger.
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
// This legacy operation requires subject-keyed rows. The built-in eraser
// uses SubjectOutboxFootprintPurger.
type SubjectOutboxPurger interface {
	// DeleteOutboxBySubject removes outbox messages whose AggregateID equals subjectID
	// and returns the count removed.
	DeleteOutboxBySubject(ctx context.Context, subjectID string) (int64, error)
}

// SubjectIdempotencyPurger is an OPTIONAL IdempotencyStore extension supporting GDPR
// erasure of a data subject's idempotency records. Records are keyed by a command hash
// and are TTL-bounded, but the optional Response payload can hold PII. This deletes the
// subject's records by AggregateID. This legacy operation requires subject-keyed
// rows. The built-in eraser uses SubjectIdempotencyFootprintPurger.
type SubjectIdempotencyPurger interface {
	// DeleteIdempotencyBySubject removes idempotency records whose AggregateID equals
	// subjectID and returns the count removed.
	DeleteIdempotencyBySubject(ctx context.Context, subjectID string) (int64, error)
}

// Footprint-aware subject purgers and counters.
//
// Built-in erasers select resources by exclusive stream IDs from the subject's
// resolved footprint. With mink.WithDerivedAggregateIDs they can also use the
// raw aggregate IDs after the first dash for audit, saga and idempotency stores.
// This requires globally unique IDs. A subject ID is used separately as an
// audit actor. It never grants ownership of a resource with a matching ID.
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
// column holds the producing stream ID, so the eraser passes exclusive stream IDs only.
type SubjectOutboxFootprintPurger interface {
	// DeleteOutboxByAggregateIDs removes outbox messages whose AggregateID equals any
	// of aggregateIDs (exact match, de-duplicated) and returns the count removed. An
	// empty slice returns (0, nil) without touching the store.
	DeleteOutboxByAggregateIDs(ctx context.Context, aggregateIDs []string) (int64, error)
}

// SubjectAuditFootprintPurger is an OPTIONAL AuditStore extension that deletes audit
// entries whose AggregateID is any of aggregateIDs. The eraser separately
// uses SubjectAuditActorPurger for actions performed by the subject.
type SubjectAuditFootprintPurger interface {
	// DeleteAuditByAggregateIDs removes audit entries whose AggregateID equals any of
	// aggregateIDs (exact match, de-duplicated) and returns the count removed. An
	// empty slice returns (0, nil) without touching the store.
	DeleteAuditByAggregateIDs(ctx context.Context, aggregateIDs []string) (int64, error)
}

// SubjectIdempotencyFootprintPurger is an OPTIONAL IdempotencyStore extension that
// deletes idempotency records whose AggregateID is any of aggregateIDs.
type SubjectIdempotencyFootprintPurger interface {
	// DeleteIdempotencyByAggregateIDs removes idempotency records whose AggregateID
	// equals any of aggregateIDs (exact match, de-duplicated) and returns the count
	// removed. An empty slice returns (0, nil) without touching the store.
	DeleteIdempotencyByAggregateIDs(ctx context.Context, aggregateIDs []string) (int64, error)
}

// SubjectSagaFootprintPurger is an OPTIONAL SagaStore extension that deletes saga
// states whose CorrelationID is any of correlationIDs. A saga's correlation id is
// derived by the saga's correlation function — frequently the subject's stream or
// aggregate id. The mink eraser passes exclusive footprint streams and, only with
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
