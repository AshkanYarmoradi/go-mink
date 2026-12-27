package mink

import (
	"context"
	"strings"

	"go-mink.dev/adapters"
)

// Footprint-aware purger and counter extensions are aliases so applications
// can refer to these optional adapter capabilities from the root package.
type (
	// SubjectAuditActorPurger deletes audit entries by actor alone.
	SubjectAuditActorPurger = adapters.SubjectAuditActorPurger
	// SubjectOutboxFootprintPurger deletes outbox messages by producing stream id.
	SubjectOutboxFootprintPurger = adapters.SubjectOutboxFootprintPurger
	// SubjectAuditFootprintPurger deletes audit entries by targeted aggregate/stream id.
	SubjectAuditFootprintPurger = adapters.SubjectAuditFootprintPurger
	// SubjectIdempotencyFootprintPurger deletes idempotency records by aggregate/stream id.
	SubjectIdempotencyFootprintPurger = adapters.SubjectIdempotencyFootprintPurger
	// SubjectSagaFootprintPurger deletes saga states by correlation id.
	SubjectSagaFootprintPurger = adapters.SubjectSagaFootprintPurger
	// SubjectOutboxCounter counts outbox messages by producing stream id.
	SubjectOutboxCounter = adapters.SubjectOutboxCounter
	// SubjectAuditCounter counts audit entries by actor or targeted aggregate/stream id.
	SubjectAuditCounter = adapters.SubjectAuditCounter
	// SubjectIdempotencyCounter counts idempotency records by aggregate/stream id.
	SubjectIdempotencyCounter = adapters.SubjectIdempotencyCounter
	// SubjectSagaCounter counts saga states by correlation id.
	SubjectSagaCounter = adapters.SubjectSagaCounter
)

var (
	_ SubjectResidualCounter = (*auditSubjectEraser)(nil)
	_ SubjectResidualCounter = (*sagaSubjectEraser)(nil)
	_ SubjectResidualCounter = (*outboxSubjectEraser)(nil)
	_ SubjectResidualCounter = (*idempotencySubjectEraser)(nil)
	_ SubjectResidualCounter = (*snapshotSubjectEraser)(nil)

	_ derivedAggregateIDEnabler = (*auditSubjectEraser)(nil)
	_ derivedAggregateIDEnabler = (*sagaSubjectEraser)(nil)
	_ derivedAggregateIDEnabler = (*idempotencySubjectEraser)(nil)
)

// derivedAggregateIDEnabler is implemented by the built-in store-backed erasers so that
// NewDataEraser can hand them the WithDerivedAggregateIDs setting without widening the
// SubjectErasable contract. It returns a configured COPY (the registered eraser may be
// shared with other DataErasers).
type derivedAggregateIDEnabler interface {
	withDerivedAggregateIDs() SubjectErasable
}

// SubjectFootprintIDs returns the exclusive stream IDs in footprint order,
// omitting duplicates, empty IDs and identifiers that also name a shared
// aggregate. A subject ID alone never establishes ownership of a resource.
// A nil footprint or one attributed to a different subject yields no IDs.
func SubjectFootprintIDs(subjectID string, fp *SubjectFootprint) []string {
	return footprintIDs(subjectID, fp, false)
}

// SubjectFootprintIDsWithDerived also returns the raw aggregate ID after
// the first dash in each exclusive stream ID. Use this only when aggregate
// IDs are globally unique and cannot name unrelated streams or correlations.
// Shared stream IDs and their raw IDs remain protected even on collision.
func SubjectFootprintIDsWithDerived(subjectID string, fp *SubjectFootprint) []string {
	return footprintIDs(subjectID, fp, true)
}

func footprintMatches(subjectID string, fp *SubjectFootprint) bool {
	return fp != nil && (fp.SubjectID == "" || fp.SubjectID == subjectID)
}

func footprintIDs(subjectID string, fp *SubjectFootprint, derived bool) []string {
	if !footprintMatches(subjectID, fp) {
		return nil
	}
	// Pre-seed with every protected spelling. A raw ID derived from an
	// exclusive stream can itself equal the full ID of a shared stream,
	// and a shared raw ID can look like an exclusive stream.
	seen := map[string]bool{"": true}
	for _, stream := range fp.SharedStreams {
		seen[stream] = true
		if id, ok := derivedAggregateID(stream); ok {
			seen[id] = true
		}
	}
	var ids []string
	add := func(id string) {
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for _, stream := range fp.ExclusiveStreams() {
		add(stream)
		if derived {
			if id, ok := derivedAggregateID(stream); ok {
				add(id)
			}
		}
	}
	return ids
}

// derivedAggregateID extracts the aggregate id from a "Type-id" stream id: the part
// after the FIRST '-' (aggregate ids may themselves contain '-'). ok is false when
// the stream id has no '-' or an empty type or id part.
func derivedAggregateID(streamID string) (string, bool) {
	i := strings.IndexByte(streamID, '-')
	if i <= 0 || i == len(streamID)-1 {
		return "", false
	}
	return streamID[i+1:], true
}

// sharedStreamCount is the number of footprint streams a stream-keyed purge leaves
// untouched because they are shared with other subjects.
func sharedStreamCount(fp *SubjectFootprint) int {
	if fp == nil {
		return 0
	}
	return len(fp.Streams) - len(fp.ExclusiveStreams())
}

func coversStreams(subjectID string, fp *SubjectFootprint) bool {
	return footprintMatches(subjectID, fp) && !fp.Partial && len(fp.SharedStreams) == 0
}

func coversAggregates(subjectID string, fp *SubjectFootprint, derived bool) bool {
	if !derived || !coversStreams(subjectID, fp) || len(fp.Streams) == 0 {
		return false
	}
	for _, stream := range fp.Streams {
		if _, ok := derivedAggregateID(stream); !ok {
			return false
		}
	}
	return true
}

// A positive count proves a residual even for a narrow selector. Zero can
// attest cleanliness only when the selector covers the store's key scheme.
func checkedResidual(n int64, err error, complete bool) (int64, error) {
	if err == nil && n == 0 && !complete {
		return 0, ErrResidualCountUnsupported
	}
	return n, err
}

// Legacy equality purgers conflate subject identity with resource ownership.
// A missing footprint purger is a skipped store, never a fallback to bare IDs.
func purgeByFootprint(ctx context.Context, name string, fp *SubjectFootprint, ids []string,
	purge func(context.Context, []string) (int64, error),
) (SubjectErasureOutcome, error) {
	out := SubjectErasureOutcome{Name: name}
	if purge == nil {
		out.Skipped = true
		return out, nil
	}
	n, err := purge(ctx, ids)
	if err != nil {
		return out, err
	}
	out.Erased, out.FootprintAware = n, true
	out.SharedStreamsSkipped = sharedStreamCount(fp)
	return out, nil
}

// NewAuditSubjectEraser deletes rows by exclusive resource ID through
// SubjectAuditFootprintPurger and by actor through SubjectAuditActorPurger.
// These independent passes count each row once. A missing capability is
// reported as skipped even if the other pass succeeded.
func NewAuditSubjectEraser(store AuditStore) SubjectErasable {
	return &auditSubjectEraser{store: store}
}

type auditSubjectEraser struct {
	store   AuditStore
	derived bool
}

func (a *auditSubjectEraser) ErasableName() string { return "audit" }

func (a *auditSubjectEraser) withDerivedAggregateIDs() SubjectErasable {
	return &auditSubjectEraser{store: a.store, derived: true}
}

func (a *auditSubjectEraser) EraseSubject(ctx context.Context, subjectID string, fp *SubjectFootprint) (SubjectErasureOutcome, error) {
	var purge func(context.Context, []string) (int64, error)
	if p, ok := a.store.(SubjectAuditFootprintPurger); ok {
		purge = p.DeleteAuditByAggregateIDs
	}
	out, err := purgeByFootprint(ctx, a.ErasableName(), fp, footprintIDs(subjectID, fp, a.derived), purge)
	if err != nil {
		return out, err
	}
	actor, ok := a.store.(SubjectAuditActorPurger)
	if !ok {
		out.Skipped = true
		return out, nil
	}
	n, err := actor.DeleteAuditByActor(ctx, subjectID)
	if err != nil {
		return out, err
	}
	out.Erased += n
	return out, nil
}

// CountSubjectResidual counts actor rows and eligible target rows once.
func (a *auditSubjectEraser) CountSubjectResidual(ctx context.Context, subjectID string, fp *SubjectFootprint) (int64, error) {
	counter, ok := a.store.(SubjectAuditCounter)
	if !ok {
		return 0, ErrResidualCountUnsupported
	}
	n, err := counter.CountAuditBySubject(ctx, subjectID, footprintIDs(subjectID, fp, a.derived))
	return checkedResidual(n, err, coversAggregates(subjectID, fp, a.derived))
}

// NewSagaSubjectEraser deletes sagas correlated on exclusive stream IDs or,
// with WithDerivedAggregateIDs, their globally unique aggregate IDs. Supply
// a custom SubjectErasable for other business correlation schemes.
func NewSagaSubjectEraser(store SagaStore) SubjectErasable {
	return &sagaSubjectEraser{store: store}
}

type sagaSubjectEraser struct {
	store   SagaStore
	derived bool
}

func (s *sagaSubjectEraser) ErasableName() string { return "saga" }

func (s *sagaSubjectEraser) withDerivedAggregateIDs() SubjectErasable {
	return &sagaSubjectEraser{store: s.store, derived: true}
}

func (s *sagaSubjectEraser) EraseSubject(ctx context.Context, subjectID string, fp *SubjectFootprint) (SubjectErasureOutcome, error) {
	var footprint func(context.Context, []string) (int64, error)
	if p, ok := s.store.(SubjectSagaFootprintPurger); ok {
		footprint = p.DeleteSagasByCorrelationIDs
	}
	return purgeByFootprint(ctx, s.ErasableName(), fp, footprintIDs(subjectID, fp, s.derived), footprint)
}

// CountSubjectResidual counts sagas under the same correlation IDs as the purge.
func (s *sagaSubjectEraser) CountSubjectResidual(ctx context.Context, subjectID string, fp *SubjectFootprint) (int64, error) {
	counter, ok := s.store.(SubjectSagaCounter)
	if !ok {
		return 0, ErrResidualCountUnsupported
	}
	n, err := counter.CountSagasByCorrelationIDs(ctx, footprintIDs(subjectID, fp, s.derived))
	return checkedResidual(n, err, coversAggregates(subjectID, fp, s.derived))
}

// NewOutboxSubjectEraser deletes messages of any status by exclusive
// producing stream ID. The outbox never uses derived aggregate IDs.
func NewOutboxSubjectEraser(store OutboxStore) SubjectErasable {
	return &outboxSubjectEraser{store: store}
}

type outboxSubjectEraser struct {
	store OutboxStore
}

func (o *outboxSubjectEraser) ErasableName() string { return "outbox" }

// A shared aggregate's raw ID can equal an unrelated stream ID. Outbox
// rows always name the producing stream, so only exact stream matches matter.
func outboxStreamIDs(subjectID string, fp *SubjectFootprint) []string {
	if !footprintMatches(subjectID, fp) {
		return nil
	}
	return fp.ExclusiveStreams()
}

func (o *outboxSubjectEraser) EraseSubject(ctx context.Context, subjectID string, fp *SubjectFootprint) (SubjectErasureOutcome, error) {
	var footprint func(context.Context, []string) (int64, error)
	if p, ok := o.store.(SubjectOutboxFootprintPurger); ok {
		footprint = p.DeleteOutboxByAggregateIDs
	}
	return purgeByFootprint(ctx, o.ErasableName(), fp, outboxStreamIDs(subjectID, fp), footprint)
}

// CountSubjectResidual counts messages under the same stream IDs as the purge.
func (o *outboxSubjectEraser) CountSubjectResidual(ctx context.Context, subjectID string, fp *SubjectFootprint) (int64, error) {
	counter, ok := o.store.(SubjectOutboxCounter)
	if !ok {
		return 0, ErrResidualCountUnsupported
	}
	n, err := counter.CountOutboxByAggregateIDs(ctx, outboxStreamIDs(subjectID, fp))
	return checkedResidual(n, err, coversStreams(subjectID, fp))
}

// NewIdempotencySubjectEraser deletes records keyed by exclusive stream IDs
// or, with WithDerivedAggregateIDs, their globally unique aggregate IDs.
func NewIdempotencySubjectEraser(store IdempotencyStore) SubjectErasable {
	return &idempotencySubjectEraser{store: store}
}

type idempotencySubjectEraser struct {
	store   IdempotencyStore
	derived bool
}

func (i *idempotencySubjectEraser) ErasableName() string { return "idempotency" }

func (i *idempotencySubjectEraser) withDerivedAggregateIDs() SubjectErasable {
	return &idempotencySubjectEraser{store: i.store, derived: true}
}

func (i *idempotencySubjectEraser) EraseSubject(ctx context.Context, subjectID string, fp *SubjectFootprint) (SubjectErasureOutcome, error) {
	var footprint func(context.Context, []string) (int64, error)
	if p, ok := i.store.(SubjectIdempotencyFootprintPurger); ok {
		footprint = p.DeleteIdempotencyByAggregateIDs
	}
	return purgeByFootprint(ctx, i.ErasableName(), fp, footprintIDs(subjectID, fp, i.derived), footprint)
}

// CountSubjectResidual counts records under the same IDs as the purge.
func (i *idempotencySubjectEraser) CountSubjectResidual(ctx context.Context, subjectID string, fp *SubjectFootprint) (int64, error) {
	counter, ok := i.store.(SubjectIdempotencyCounter)
	if !ok {
		return 0, ErrResidualCountUnsupported
	}
	n, err := counter.CountIdempotencyByAggregateIDs(ctx, footprintIDs(subjectID, fp, i.derived))
	return checkedResidual(n, err, coversAggregates(subjectID, fp, i.derived))
}

// NewSnapshotSubjectEraser wraps a SnapshotAdapter as a SubjectErasable that deletes the
// snapshot of each stream in the subject's resolved footprint. Snapshots serialize
// decrypted aggregate STATE in plaintext, which crypto-shredding does NOT touch, so an
// un-deleted snapshot leaves the subject's PII recoverable. Snapshots of streams shared
// with other subjects are deleted too (SharedStreamsSkipped stays 0): a snapshot is a
// rebuildable cache, so deleting it loses nothing for the co-tenants while keeping it
// would preserve the subject's plaintext state. DeleteSnapshot is idempotent, so Erased
// counts the footprint streams whose snapshot was cleared. It also implements
// SubjectResidualCounter: a footprint stream that still has a snapshot counts as one
// residual row (one LoadSnapshot per footprint stream). Register with the
// WithSubjectStore option of NewDataEraser.
func NewSnapshotSubjectEraser(adapter adapters.SnapshotAdapter) SubjectErasable {
	return &snapshotSubjectEraser{adapter: adapter}
}

type snapshotSubjectEraser struct{ adapter adapters.SnapshotAdapter }

func (s *snapshotSubjectEraser) ErasableName() string { return "snapshot" }

func (s *snapshotSubjectEraser) EraseSubject(ctx context.Context, _ string, fp *SubjectFootprint) (SubjectErasureOutcome, error) {
	// Snapshots are keyed by stream, so this eraser is footprint-driven by nature.
	out := SubjectErasureOutcome{Name: s.ErasableName(), FootprintAware: true}
	if fp == nil || len(fp.Streams) == 0 {
		return out, nil
	}
	var firstErr error
	for _, streamID := range fp.Streams {
		if err := s.adapter.DeleteSnapshot(ctx, streamID); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		out.Erased++
	}
	return out, firstErr
}

// CountSubjectResidual counts the footprint streams that still have a snapshot.
// Implements SubjectResidualCounter.
func (s *snapshotSubjectEraser) CountSubjectResidual(ctx context.Context, _ string, fp *SubjectFootprint) (int64, error) {
	if fp == nil || len(fp.Streams) == 0 {
		return 0, nil
	}
	var n int64
	for _, streamID := range fp.Streams {
		snap, err := s.adapter.LoadSnapshot(ctx, streamID)
		if err != nil {
			return n, err
		}
		if snap != nil {
			n++
		}
	}
	return n, nil
}
