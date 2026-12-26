package postgres

import (
	"context"
	"fmt"
	"reflect"
	"time"

	mink "go-mink.dev"
)

// SelectBefore reads the next page strictly below (at, key) in PostgreSQL
// tuple order. OrderBy must contain a descending timestamptz and descending
// text primary key from the base relation. Limit must be positive. Rows
// with NULL timestamps do not match. Use Select for an unbounded first cursor.
func SelectBefore[R any](ctx context.Context, q SelectQuery, at time.Time, key string) ([]R, error) {
	p, query, args, err := buildPage[R](q, &seekPosition{at, key})
	if err != nil {
		return nil, err
	}
	return selectRows[R](ctx, q.From.exec, p, query, args)
}

type seekPosition struct {
	at  time.Time
	key string
}

func (s seekPosition) predicate(scope relationScope, q SelectQuery, bind func(any) string) (string, error) {
	if q.Limit <= 0 || len(q.OrderBy) != 2 || !q.OrderBy[0].Desc || !q.OrderBy[1].Desc {
		return "", fmt.Errorf("%w: seek requires two descending fields and a positive limit", mink.ErrInvalidQuery)
	}
	pk, err := q.From.declaredKey()
	if err != nil {
		return "", err
	}
	// Resolve against only the driving table. A joined key may repeat.
	base := relationScope{q.From.alias: scope[q.From.alias]}
	at, clock, err := base.lookup(q.OrderBy[0].Field, modelField)
	if err != nil {
		return "", err
	}
	key, field, err := base.lookup(q.OrderBy[1].Field, modelField)
	if err != nil {
		return "", err
	}
	if scalarType(clock.Type) != reflect.TypeFor[time.Time]() || comparisonFamily(clock) != "TIMESTAMPTZ" ||
		key != qualifiedColumn(q.From.alias, pk) || field.Type.Kind() != reflect.String || comparisonFamily(field) != "TEXT" {
		return "", fmt.Errorf("%w: seek requires a timestamptz followed by the text primary key", mink.ErrInvalidQuery)
	}
	return "(" + at + ", " + key + ") < (" + bind(s.at) + ", " + bind(s.key) + ")", nil
}
