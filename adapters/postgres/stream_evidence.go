package postgres

import (
	"context"
	"fmt"
	"time"

	mink "go-mink.dev"
)

// StreamEvidence scopes one statement to literal, case-sensitive stream ID
// prefixes in an exact catalog schema name. A nonempty list is required.
// An empty prefix matches every stream. Overlapping prefixes count separately
// in grouped reads. A repeated prefix contributes once per occurrence.
//
// Methods accept a PostgreSQL *sql.DB, *sql.Conn or caller-owned *sql.Tx.
// Like EvidenceQuery, they see visible rows even across position gaps. Never
// advance a subscription checkpoint from these results.
type StreamEvidence struct {
	Schema   string
	Prefixes []string
}

// PositionedPayload contains the original JSON and its position and type.
type PositionedPayload struct {
	GlobalPosition uint64
	EventType      string
	Data           []byte
}

// PrefixTypeCount counts events of a stored type under a stream prefix.
type PrefixTypeCount struct {
	StreamPrefix string
	EventType    string
	Events       int64
}

func (q StreamEvidence) source(args *parameters, grouped bool) (SQLPart, error) {
	if len(q.Prefixes) == 0 || len(q.Prefixes) > 65535-len(*args) {
		return SQLPart{}, fmt.Errorf("%w: invalid event stream prefix list", mink.ErrInvalidQuery)
	}
	parts := make([]SQLPart, len(q.Prefixes))
	for i, prefix := range q.Prefixes {
		value := args.part(prefix)
		if grouped {
			parts[i] = Fragment("({{}}::text)", value)
		} else {
			parts[i] = Fragment("starts_with(e.stream_id, {{}}::text)", value)
		}
	}
	table := Ident(q.Schema, "events")
	if grouped {
		return Fragment("{{}} e JOIN (VALUES {{}}) AS p(prefix) ON starts_with(e.stream_id, p.prefix)", table, JoinSQL(", ", parts...)), nil
	}
	return Fragment("{{}} e WHERE ({{}})", table, JoinSQL(" OR ", parts...)), nil
}

// PayloadsAfter returns up to limit events strictly after the cursor, in
// ascending position order. Provide at least one stored type. Each position
// appears at most once even when several prefixes match. A zero limit reads
// no rows. A scan error discards the page. A terminal iteration error returns
// the usable prefix and the error.
func (q StreamEvidence) PayloadsAfter(ctx context.Context, handle any, after uint64, types []string, limit int) ([]PositionedPayload, error) {
	if limit < 0 || len(types) == 0 || len(types) > 65533 {
		return nil, fmt.Errorf("%w: invalid event types or page size", mink.ErrInvalidQuery)
	}
	args := parameters{after, limit}
	names := make([]SQLPart, len(types))
	for i, name := range types {
		names[i] = args.part(name)
	}
	source, err := q.source(&args, false)
	if err != nil {
		return nil, err
	}
	stmt := Native("events.stream-payloads", Many, evidenceHandles, `SELECT e.global_position, e.event_type, e.data FROM {{}}
        AND e.global_position > $1 AND e.event_type IN ({{}})
        ORDER BY e.global_position LIMIT $2`, source, JoinSQL(", ", names...))
	return readEvidence(ctx, handle, stmt, args, func(rows *Rows, p *PositionedPayload) error {
		return rows.Scan(&p.GlobalPosition, &p.EventType, &p.Data)
	})
}

// StreamsSince returns distinct stream IDs with an event at or after since.
// Order is unspecified. Error handling follows PayloadsAfter.
func (q StreamEvidence) StreamsSince(ctx context.Context, handle any, since time.Time) ([]string, error) {
	var args parameters
	source, err := q.source(&args, false)
	if err != nil {
		return nil, err
	}
	stmt := Native("events.streams-since", Many, evidenceHandles, `SELECT DISTINCT e.stream_id FROM {{}} AND e."timestamp" >= {{}}`, source, args.part(since))
	return readEvidence(ctx, handle, stmt, args, func(rows *Rows, id *string) error {
		return rows.Scan(id)
	})
}

// TypeCounts returns one count per matching prefix and event type, ordered
// by prefix then type. Error handling follows PayloadsAfter.
func (q StreamEvidence) TypeCounts(ctx context.Context, handle any) ([]PrefixTypeCount, error) {
	var args parameters
	source, err := q.source(&args, true)
	if err != nil {
		return nil, err
	}
	stmt := Native("events.stream-type-counts", Many, evidenceHandles, `SELECT p.prefix, e.event_type, count(*) FROM {{}}
        GROUP BY p.prefix, e.event_type ORDER BY p.prefix, e.event_type`, source)
	return readEvidence(ctx, handle, stmt, args, func(rows *Rows, c *PrefixTypeCount) error {
		return rows.Scan(&c.StreamPrefix, &c.EventType, &c.Events)
	})
}

// MissingCustomAfter counts events strictly after the cursor by matching
// prefix when the given custom metadata key is absent, JSON null or an
// empty string. Prefixes without matches are omitted. Only a terminal
// iteration error can return partial results.
func (q StreamEvidence) MissingCustomAfter(ctx context.Context, handle any, after uint64, key string) (map[string]int, error) {
	args := parameters{after, key}
	source, err := q.source(&args, true)
	if err != nil {
		return nil, err
	}
	stmt := Native("events.missing-custom", Many, evidenceHandles, `SELECT p.prefix, count(*) FROM {{}}
        WHERE e.global_position > $1 AND COALESCE(e.metadata->'custom'->>($2::text), '') = ''
        GROUP BY p.prefix`, source)
	rows, err := stmt.Query(ctx, handle, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	counts := map[string]int{}
	for rows.Next() {
		var prefix string
		var n int
		if err := rows.Scan(&prefix, &n); err != nil {
			return nil, err
		}
		counts[prefix] = n
	}
	return counts, rows.Err()
}
