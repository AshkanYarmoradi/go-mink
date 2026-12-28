package postgres

import (
	"context"
	"fmt"
	"time"

	mink "go-mink.dev"
)

// EventReference matches a literal Value against any selected source in
// stored events. Schema is one SQL identifier spelling. Empty EventType
// and StreamID impose no restriction. TenantID checks metadata.tenantId.
// CustomKeys checks individual metadata.custom values as text. QuotedData
// looks for the JSONB-quoted value anywhere in PostgreSQL's JSONB text, even
// in object keys. This is advisory attribution, never authorization.
type EventReference struct {
	Schema     string
	EventType  string
	StreamID   string
	Value      string
	TenantID   bool
	CustomKeys []string
	QuotedData bool
}

// ReferencedEvent holds raw stored JSON, including the original metadata.
// Callers choose how to interpret legacy or nonstandard metadata.
type ReferencedEvent struct {
	ID             string
	StreamID       string
	Version        int64
	Type           string
	Data           []byte
	Metadata       []byte
	GlobalPosition uint64
	Timestamp      time.Time
}

// AuditAfter reads matching rows in ascending position order after the
// exclusive cursor. Zero limit returns no results. Only row versions older
// than the current snapshot's xmin qualify. A concurrent rewrite may hide
// even a low position, so these rows cannot advance a feed checkpoint.
// Use a fresh read-only transaction for long-retained events. Once this
// transaction has an XID, a negative age can also mean a child transaction
// and is conservatively excluded. A reused 32-bit XID is ambiguous.
//
// Pass a PostgreSQL *sql.DB, *sql.Conn or caller-owned *sql.Tx. Any error
// discards the result.
func (q EventReference) AuditAfter(ctx context.Context, handle any, after uint64, limit int) ([]ReferencedEvent, error) {
	stmt, args, err := q.statement(after, limit)
	if err != nil {
		return nil, err
	}
	events, err := readEvidence(ctx, handle, stmt, args, func(rows *Rows, event *ReferencedEvent) error {
		return rows.Scan(&event.ID, &event.StreamID, &event.Version, &event.Type, &event.Data, &event.Metadata, &event.GlobalPosition, &event.Timestamp)
	})
	if err != nil {
		return nil, err
	}
	return events, nil
}

// A frozen tuple can retain an xmin more than 2^31 transactions old. In a
// reader without an assigned XID, a visible tuple cannot be from the future,
// so negative signed ages are historical. Convert xid8 directly to xid to
// keep the low 32 bits after the first epoch.
const auditHorizon = `(age(xmin) > age(pg_snapshot_xmin(pg_current_snapshot())::xid)
        OR (pg_current_xact_id_if_assigned() IS NULL AND age(xmin) < 0))`

func (q EventReference) statement(after uint64, limit int) (Statement, []any, error) {
	if limit < 0 || (!q.TenantID && len(q.CustomKeys) == 0 && !q.QuotedData) || len(q.CustomKeys) > 65535 {
		return Statement{}, nil, fmt.Errorf("%w: invalid event reference filters", mink.ErrInvalidQuery)
	}
	args := parameters{after}
	filters := []SQLPart{Fragment("global_position > $1"), Fragment(auditHorizon)}
	if q.EventType != "" {
		filters = append(filters, Fragment("event_type = {{}}", args.part(q.EventType)))
	}
	if q.StreamID != "" {
		filters = append(filters, Fragment("stream_id = {{}}", args.part(q.StreamID)))
	}
	var matches []SQLPart
	value := args.part(q.Value)
	if q.TenantID {
		matches = append(matches, Fragment("metadata->>'tenantId' = {{}}", value))
	}
	for _, k := range q.CustomKeys {
		matches = append(matches, Fragment("metadata->'custom'->>({{}}::text) = {{}}", args.part(k), value))
	}
	if q.QuotedData {
		// Use PostgreSQL's JSONB escaping on both sides, including control
		// characters. Literal substring matching needs no wildcard escaping.
		matches = append(matches, Fragment("strpos(data::text, to_jsonb({{}}::text)::text) > 0", value))
	}
	filters = append(filters, Fragment("({{}})", JoinSQL(" OR ", matches...)))
	stmt := Native("events.audit-references", Many, evidenceHandles, `SELECT event_id, stream_id, version, event_type, data, metadata, global_position, timestamp
        FROM {{}}.events WHERE {{}} ORDER BY global_position LIMIT {{}}`,
		SpelledIdent(q.Schema), JoinSQL(" AND ", filters...), args.part(limit))
	return stmt, args, nil
}
