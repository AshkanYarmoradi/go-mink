package postgres

import (
	"context"
	"fmt"
	"time"

	mink "go-mink.dev"
)

const evidenceHandles = OnPool | InTx | OnSession

func (args *parameters) part(value any) SQLPart {
	*args = append(*args, value)
	return Placeholder(len(*args))
}

// EvidenceQuery selects events visible to one PostgreSQL statement, including
// the caller's own writes. It bypasses the feed transaction-age filter. Never
// advance a subscription checkpoint from these results.
//
// Schema is one SQL identifier spelling. Specify event types, literal prefixes
// or both. Since is inclusive. A nonempty Field requires either Equal or
// Prefixes. Comparisons use PostgreSQL ->> text for a single top-level key.
// Missing keys and JSON null do not match. Limit zero returns all matches.
type EvidenceQuery struct {
	Schema     string
	EventTypes []string
	Since      *time.Time
	Field      string
	Equal      *string
	Prefixes   []string
	Limit      int
}

// EventPayload contains raw stored JSON and its stream identifier.
type EventPayload struct {
	StreamID string
	Data     []byte
}

// FieldEvidence records the latest matching timestamp per field text and stream.
type FieldEvidence struct {
	Value    string
	StreamID string
	LastAt   time.Time
}

// Payloads returns raw events in ascending global position. Pass a PostgreSQL
// *sql.DB, *sql.Conn or *sql.Tx. A scan failure discards the result. A terminal
// iteration failure returns the usable prefix and the error.
func (q EvidenceQuery) Payloads(ctx context.Context, handle any) ([]EventPayload, error) {
	stmt, args, err := q.statement("events.payloads")
	if err != nil {
		return nil, err
	}
	return readEvidence(ctx, handle, stmt, args, func(rows *Rows, p *EventPayload) error {
		return rows.Scan(&p.StreamID, &p.Data)
	})
}

// Streams returns distinct stream IDs in ascending order. It accepts the same
// handles and follows the same error policy as Payloads.
func (q EvidenceQuery) Streams(ctx context.Context, handle any) ([]string, error) {
	stmt, args, err := q.statement("events.streams")
	if err != nil {
		return nil, err
	}
	return readEvidence(ctx, handle, stmt, args, func(rows *Rows, id *string) error {
		return rows.Scan(id)
	})
}

// Latest returns the maximum UTC timestamp per field text and stream, ordered
// by those two keys. It requires a field filter and follows Payloads for
// handle ownership and error behavior.
func (q EvidenceQuery) Latest(ctx context.Context, handle any) ([]FieldEvidence, error) {
	stmt, args, err := q.statement("events.latest")
	if err != nil {
		return nil, err
	}
	return readEvidence(ctx, handle, stmt, args, func(rows *Rows, e *FieldEvidence) error {
		if err := rows.Scan(&e.Value, &e.StreamID, &e.LastAt); err != nil {
			return err
		}
		e.LastAt = e.LastAt.UTC()
		return nil
	})
}

func readEvidence[T any](ctx context.Context, handle any, stmt Statement, args []any, scan func(*Rows, *T) error) ([]T, error) {
	rows, err := stmt.Query(ctx, handle, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []T
	for rows.Next() {
		var row T
		if err := scan(rows, &row); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (q EvidenceQuery) statement(id literal) (Statement, []any, error) {
	exact, prefixes := q.Equal != nil, len(q.Prefixes) != 0
	if q.Limit < 0 || (!prefixes && len(q.EventTypes) == 0) || (exact && prefixes) ||
		(q.Field != "") != (exact || prefixes) || (id == "events.latest" && q.Field == "") ||
		len(q.EventTypes) > 65535 || len(q.Prefixes) > 65535 {
		return Statement{}, nil, fmt.Errorf("%w: invalid event evidence filters", mink.ErrInvalidQuery)
	}
	var args parameters
	bind := args.part
	var filters []SQLPart
	if len(q.EventTypes) != 0 {
		types := make([]SQLPart, len(q.EventTypes))
		for i, name := range q.EventTypes {
			types[i] = bind(name)
		}
		filters = append(filters, Fragment("event_type IN ({{}})", JoinSQL(", ", types...)))
	}
	if q.Since != nil {
		filters = append(filters, Fragment(`"timestamp" >= {{}}`, bind(q.Since.UTC())))
	}
	var field SQLPart
	if q.Field != "" {
		field = Fragment("(data ->> {{}}::text)", bind(q.Field))
	}
	if exact {
		filters = append(filters, Fragment("{{}} = {{}}", field, bind(*q.Equal)))
	}
	if prefixes {
		matches := make([]SQLPart, len(q.Prefixes))
		for i, prefix := range q.Prefixes {
			matches[i] = Fragment("starts_with({{}}, {{}})", field, bind(prefix))
		}
		filters = append(filters, Fragment("({{}})", JoinSQL(" OR ", matches...)))
	}
	source := Fragment("{{}}.events WHERE {{}}", SpelledIdent(q.Schema), JoinSQL(" AND ", filters...))
	limit := Fragment("LIMIT ALL")
	if q.Limit > 0 {
		limit = Fragment("LIMIT {{}}", bind(q.Limit))
	}
	switch id {
	case "events.payloads":
		return Native(id, Many, evidenceHandles, "SELECT stream_id, data FROM {{}} ORDER BY global_position {{}}", source, limit), args, nil
	case "events.streams":
		return Native(id, Many, evidenceHandles, "SELECT DISTINCT stream_id FROM {{}} ORDER BY stream_id {{}}", source, limit), args, nil
	default:
		return Native(id, Many, evidenceHandles, `SELECT {{}}, stream_id, MAX("timestamp") FROM {{}} GROUP BY 1, 2 ORDER BY 1, 2 {{}}`, field, source, limit), args, nil
	}
}
