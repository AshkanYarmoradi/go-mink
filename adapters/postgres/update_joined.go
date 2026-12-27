package postgres

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"

	mink "go-mink.dev"
)

// JoinedUpdate describes the target alias, related rows and required guard
// for a single-key update. Every join must reference a unique related key.
type JoinedUpdate struct {
	Alias string
	Joins []Join
	Where Condition
}

type caseValue struct {
	when            Condition
	then, otherwise any
}

// Case assigns one of two values in UpdateJoined or on upsert conflict.
// UpdateJoined accepts literal values. Conflict branches also accept
// Column references to target and excluded. SQL FALSE and
// UNKNOWN both select otherwise. The field belongs to the target repository
// and is unqualified. Conditions use alias-qualified names.
func Case(field string, when Condition, then, otherwise any) mink.Assignment {
	return mink.Set(field, caseValue{when, then, otherwise})
}

// UpdateJoined checks the ID, joins and guard and patches the target in one
// UPDATE ... FROM ... RETURNING statement. A missing match or suppressed
// write returns (nil, nil). Only the target is updated. Related rows are
// read from the statement snapshot without taking row locks on them.
func (r *PostgresRepository[T]) UpdateJoined(ctx context.Context, id string, q JoinedUpdate, changes ...mink.Assignment) (*T, error) {
	return r.updateJoined(ctx, r.db, id, q, changes)
}

// UpdateJoined runs the joined patch in the caller's transaction. The caller
// owns commit, rollback and transaction retries.
func (tr *TxRepository[T]) UpdateJoined(ctx context.Context, id string, q JoinedUpdate, changes ...mink.Assignment) (*T, error) {
	return tr.repo.updateJoined(ctx, tr.tx, id, q, changes)
}

// UpdateJoinedBytes applies UpdateJoined to a single bytea key, preserving
// every byte including zeroes. A nil key is invalid. An empty key is valid.
func (r *PostgresRepository[T]) UpdateJoinedBytes(ctx context.Context, id []byte, q JoinedUpdate, changes ...mink.Assignment) (*T, error) {
	return r.updateJoined(ctx, r.db, id, q, changes)
}

// UpdateJoinedBytes applies the binary-key patch in the caller's transaction.
func (tr *TxRepository[T]) UpdateJoinedBytes(ctx context.Context, id []byte, q JoinedUpdate, changes ...mink.Assignment) (*T, error) {
	return tr.repo.updateJoined(ctx, tr.tx, id, q, changes)
}

func (r *PostgresRepository[T]) updateJoined(ctx context.Context, exec dbExecutor, id any, q JoinedUpdate, changes []mink.Assignment) (*T, error) {
	query, args, err := r.buildJoinedUpdate(exec, id, q, changes)
	if err != nil {
		return nil, err
	}
	return withMutationTx(ctx, exec, func(tx dbExecutor) (*T, error) {
		return r.scanMutation(tx.QueryRowContext(ctx, query, args...))
	})
}

func (r *PostgresRepository[T]) buildJoinedUpdate(exec dbExecutor, id any, q JoinedUpdate, changes []mink.Assignment) (string, []any, error) {
	key, err := r.mutationKey()
	if err != nil {
		return "", nil, err
	}
	if raw, ok := id.([]byte); ok {
		_, idx, err := r.modelField(key)
		if err != nil {
			return "", nil, err
		}
		field := r.modelType.Field(idx)
		if raw == nil || field.Type != reflect.TypeFor[[]byte]() || comparisonFamily(field) != "BYTEA" {
			return "", nil, fmt.Errorf("%w: binary update requires a non-NULL []byte key mapped to bytea", mink.ErrInvalidQuery)
		}
	}
	target := r.As(q.Alias)
	target.exec = exec
	scope := make(relationScope)
	table, err := scope.add(target, target)
	if err != nil {
		return "", nil, err
	}
	var args parameters
	conditions := []string{qualifiedColumn(q.Alias, key) + " = " + args.bind(id)}
	var tables []string
	for _, join := range q.Joins {
		source, on, err := scope.addJoin(target, join)
		if err != nil {
			return "", nil, err
		}
		tables = append(tables, source)
		conditions = append(conditions, on)
	}
	builder := conditionBuilder{from: target, bind: args.bind, budget: 65535 - 1}
	guard, err := builder.render(scope, q.Where, 0)
	if err != nil {
		return "", nil, err
	}
	conditions = append(conditions, guard)
	set, err := r.joinedAssignments(key, scope, &builder, changes)
	if err != nil {
		return "", nil, err
	}
	if len(args) > 65535 {
		return "", nil, fmt.Errorf("%w: too many joined update parameters", mink.ErrInvalidQuery)
	}
	query := "UPDATE " + table + " SET " + strings.Join(set, ", ")
	if len(tables) > 0 {
		query += " FROM " + strings.Join(tables, ", ")
	}
	returning := make([]string, len(r.columns))
	for i, col := range r.columns {
		if reason := isValidIdentifier(col); reason != "" {
			return "", nil, fmt.Errorf("%w: column %q %s", mink.ErrInvalidQuery, col, reason)
		}
		returning[i] = qualifiedColumn(q.Alias, col)
	}
	return query + " WHERE " + strings.Join(conditions, " AND ") + " RETURNING " + strings.Join(returning, ", "), args, nil
}

func (r *PostgresRepository[T]) joinedAssignments(key string, scope relationScope, builder *conditionBuilder, changes []mink.Assignment) ([]string, error) {
	// Normalize the complete patch to detect duplicate columns across both
	// ordinary and conditional assignments. Check even the unused branch.
	patch := slices.Clone(changes)
	for i, change := range changes {
		switch change.Value.(type) {
		case keySource, clockValue:
			if change.IfNull {
				return nil, fmt.Errorf("%w: joined expression cannot use SetIfNull", mink.ErrInvalidQuery)
			}
			_, idx, err := r.modelField(change.Field)
			if err != nil {
				return nil, err
			}
			patch[i].Value = reflect.Zero(r.modelType.Field(idx).Type).Interface()
		}
		if c, ok := change.Value.(caseValue); ok {
			if change.IfNull {
				return nil, fmt.Errorf("%w: Case cannot be combined with SetIfNull", mink.ErrInvalidQuery)
			}
			patch[i].Value = c.then
		}
	}
	set, err := mink.PrepareAssignments[T](key, patch)
	if err != nil {
		return nil, err
	}
	if err := r.validateComputed(set); err != nil {
		return nil, err
	}
	alias := builder.from.alias
	out := make([]string, len(set))
	for i, a := range set {
		if clock, ok := changes[i].Value.(clockValue); ok {
			_, field, err := scope.lookup(alias+"."+a.Field, modelField)
			if err != nil {
				return nil, err
			}
			value, err := clock.sql(field, builder.bind)
			if err != nil {
				return nil, err
			}
			out[i] = quoteIdentifier(a.Field) + " = " + value
			continue
		}
		if src, ok := changes[i].Value.(keySource); ok {
			value, err := src.subquery(scope, builder, a.Field)
			if err != nil {
				return nil, err
			}
			out[i] = quoteIdentifier(a.Field) + " = " + value
			continue
		}
		c, ok := changes[i].Value.(caseValue)
		if !ok {
			out[i] = renderAssignment(a, alias, builder.bind)
			continue
		}
		other, err := mink.PrepareAssignments[T](key, []mink.Assignment{mink.Set(a.Field, c.otherwise)})
		if err != nil {
			return nil, err
		}
		_, computedThen := a.Value.(mink.IntegerExpression)
		_, computedElse := other[0].Value.(mink.IntegerExpression)
		if computedThen || computedElse {
			return nil, fmt.Errorf("%w: Case requires literal branch values", mink.ErrInvalidQuery)
		}
		cond, err := builder.render(scope, c.when, 0)
		if err != nil {
			return nil, err
		}
		// The unreachable ELSE supplies the column type to PostgreSQL's CASE
		// resolver. Two untyped parameters alone would resolve to text.
		out[i] = fmt.Sprintf("%s = CASE WHEN %s THEN %s WHEN TRUE THEN %s ELSE %s END",
			quoteIdentifier(a.Field), cond, builder.bind(a.Value), builder.bind(other[0].Value), qualifiedColumn(alias, a.Field))
	}
	return out, nil
}
