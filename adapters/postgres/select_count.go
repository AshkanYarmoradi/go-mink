package postgres

import (
	"context"
	"fmt"
	"reflect"
	"strings"

	mink "go-mink.dev"
)

// Count counts rows for an empty field or non-NULL values of a qualified
// field. Only From, Joins and Where are accepted. Empty input returns zero.
// The query uses the pool or caller-owned transaction of From.
func Count(ctx context.Context, q SelectQuery, field string) (int64, error) {
	query, args, err := buildCount(q, field, "", nil)
	if err != nil {
		return 0, err
	}
	if err := requireExecutor(q.From.exec); err != nil {
		return 0, err
	}
	var n int64
	if err := q.From.exec.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("mink/postgres: count: %w", err)
	}
	return n, nil
}

// GroupCount pairs one group key with its row or non-NULL field count.
type GroupCount[K any] struct {
	Key   K
	Count int64
}

// CountBy applies Count to each distinct value of group after filtering.
// It returns groups in key order with NULL last. Use a pointer K for a
// nullable or left-joined group. Empty input yields no groups.
func CountBy[K any](ctx context.Context, q SelectQuery, group, field string) ([]GroupCount[K], error) {
	query, args, err := buildCount(q, field, group, reflect.TypeFor[K]())
	if err != nil {
		return nil, err
	}
	p := projection{indexes: []int{0, 1}}
	return selectRows[GroupCount[K]](ctx, q.From.exec, p, query, args)
}

func buildCount(q SelectQuery, field, group string, keyType reflect.Type) (string, []any, error) {
	if len(q.Fields) != 0 || q.Distinct || q.Limit != 0 || len(q.OrderBy) != 0 {
		return "", nil, fmt.Errorf("%w: count accepts only From, Joins and Where", mink.ErrInvalidQuery)
	}
	var args parameters
	scope, source, where, err := compileRead(q, args.bind)
	if err != nil {
		return "", nil, err
	}
	column := "*"
	if field != "" {
		column, _, err = scope.resolve(field)
		if err != nil {
			return "", nil, err
		}
	}
	result := "COUNT(" + column + ")"
	if where != "" {
		source += " WHERE " + where
	}
	if keyType != nil {
		key, err := scope.groupColumn(group, keyType)
		if err != nil {
			return "", nil, err
		}
		result = key + ", " + result
		source += " GROUP BY " + key + " ORDER BY " + key + " NULLS LAST"
	}
	return "SELECT " + result + " FROM " + source, args, nil
}

func (scope relationScope) groupColumn(group string, typ reflect.Type) (string, error) {
	key, field, err := scope.lookup(group, modelField)
	if err != nil {
		return "", err
	}
	if !matchingTypes(typ, field.Type) || comparisonFamily(field) == "" {
		return "", fmt.Errorf("%w: cannot group %q into %s", mink.ErrInvalidQuery, group, typ)
	}
	alias, _, _ := strings.Cut(group, ".")
	col, _ := parseFieldTag(field)
	if typ.Kind() != reflect.Pointer && (scope[alias].left != nil || col.Nullable || field.Type.Kind() == reflect.Pointer) {
		return "", fmt.Errorf("%w: nullable group %q requires a pointer result", mink.ErrInvalidQuery, group)
	}
	return key, nil
}
