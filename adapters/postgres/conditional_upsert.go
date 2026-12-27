package postgres

import (
	"context"
	"fmt"
	"reflect"
	"slices"

	mink "go-mink.dev"
)

// UpsertWhen is UpsertReturning with a required relational conflict guard
// instead of patch.Guard. Use target and excluded as the two relation aliases.
// The guard never suppresses a new insert.
func (r *PostgresRepository[T]) UpsertWhen(ctx context.Context, patch mink.UpsertPatch, guard Condition) (*T, error) {
	return r.upsertWhen(ctx, r.db, patch, guard)
}

// UpsertWhen executes a conditional upsert in the caller's transaction.
func (tr *TxRepository[T]) UpsertWhen(ctx context.Context, patch mink.UpsertPatch, guard Condition) (*T, error) {
	return tr.repo.upsertWhen(ctx, tr.tx, patch, guard)
}

func (r *PostgresRepository[T]) upsertWhen(ctx context.Context, exec dbExecutor, patch mink.UpsertPatch, guard Condition) (*T, error) {
	if guard.op == "" || patch.Guard != nil {
		return nil, fmt.Errorf("%w: UpsertWhen requires one relational guard and no patch guard", mink.ErrInvalidQuery)
	}
	return r.upsertReturning(ctx, exec, patch, guard)
}

type conditionalIncrement struct {
	when Condition
	by   int64
}

// IncrementIf adds by to a signed integer on conflict only when the condition
// is true. False and unknown leave the original value untouched.
func IncrementIf(field string, when Condition, by int64) mink.Assignment {
	return mink.Set(field, conditionalIncrement{when, by})
}

// Normalize the complete patch with the usual key and duplicate checks.
// Substitute only a validation value for each SQL expression. Both operands
// are checked against the destination before any SQL is sent.
func (r *PostgresRepository[T]) prepareConflict(p mink.UpsertPatch) (mink.UpsertPatch, error) {
	p.Update = slices.Clone(p.Update)
	for i, a := range p.Update {
		switch v := a.Value.(type) {
		case Column, caseValue:
			if a.IfNull {
				return mink.UpsertPatch{}, fmt.Errorf("%w: conditional expression cannot use SetIfNull", mink.ErrInvalidQuery)
			}
			_, idx, err := r.modelField(a.Field)
			if err != nil {
				return mink.UpsertPatch{}, err
			}
			p.Update[i].Value = reflect.Zero(r.modelType.Field(idx).Type).Interface()
		case conditionalIncrement:
			p.Update[i].Value = mink.IntegerExpression{Operand: v.by}
		}
	}
	return r.validateUpsert(p)
}

func (r *PostgresRepository[T]) conflictAssignments(set, original []mink.Assignment, scope relationScope, b *conditionBuilder) ([]string, error) {
	parts := make([]string, len(set))
	for i, a := range set {
		var value string
		var err error
		stored := qualifiedColumn("target", a.Field)
		switch v := original[i].Value.(type) {
		case Column:
			value, err = r.conflictValue(a.Field, v, scope, b.bind)
		case caseValue:
			var test, yes, no string
			test, err = b.render(scope, v.when, 0)
			if err != nil {
				return nil, err
			}
			yes, err = r.conflictValue(a.Field, v.then, scope, b.bind)
			if err != nil {
				return nil, err
			}
			no, err = r.conflictValue(a.Field, v.otherwise, scope, b.bind)
			// As in UpdateJoined the final, unreachable arm types two literals.
			value = fmt.Sprintf("CASE WHEN %s THEN %s WHEN TRUE THEN %s ELSE %s END", test, yes, no, stored)
		case conditionalIncrement:
			var test string
			test, err = b.render(scope, v.when, 0)
			value = fmt.Sprintf("CASE WHEN %s THEN %s + %s ELSE %s END", test, stored, b.bind(v.by), stored)
		default:
			parts[i] = renderAssignment(a, "target", b.bind)
			continue
		}
		if err != nil {
			return nil, err
		}
		parts[i] = quoteIdentifier(a.Field) + " = " + value
	}
	return parts, nil
}

func (r *PostgresRepository[T]) conflictValue(field string, v any, scope relationScope, bind func(any) string) (string, error) {
	if ref, ok := v.(Column); ok {
		expr, src, err := scope.lookup(string(ref), modelField)
		if err != nil {
			return "", err
		}
		_, idx, err := r.modelField(field)
		if err != nil {
			return "", err
		}
		if !comparableColumns(r.modelType.Field(idx), src) {
			return "", fmt.Errorf("%w: incompatible conflict source %q for %q", mink.ErrInvalidQuery, ref, field)
		}
		return expr, nil
	}
	if _, ok := v.(mink.IntegerExpression); ok {
		return "", fmt.Errorf("%w: use IncrementIf for conditional increments", mink.ErrInvalidQuery)
	}
	// prepareConflict already protected the full key and validated the target.
	// Normalize this literal without assuming the model has a scalar ID.
	literal, _, err := mink.PrepareInsert[T]([]mink.Assignment{mink.Set(field, v)}, nil)
	if err != nil {
		return "", err
	}
	return bind(literal[0].Value), nil
}
