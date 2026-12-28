package postgres

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	mink "go-mink.dev"
)

// UpdateKey applies a guarded queue patch to one complete string key. Supply
// every pk field in key and a qualified condition such as the current token.
// The caller chooses whether expiration is also part of the guard. Returns
// false without error for a missing row or rejected guard. WithTx on target
// leaves commit, rollback on error and transaction retries to the caller.
func UpdateKey(ctx context.Context, target Relation, key map[string]string, guard Condition, changes ...mink.Assignment) (bool, error) {
	if target.queuePatch == nil || guard.op == "" {
		return false, fmt.Errorf("%w: a keyed update requires a queue and guard", mink.ErrInvalidQuery)
	}
	patch, err := target.queuePatch(mink.LeaseFields{}, changes)
	if err != nil {
		return false, err
	}
	condition, err := patch.keyGuard(target, key, guard)
	if err != nil {
		return false, err
	}
	var args parameters
	_, table, where, err := compileRelations(target, nil, condition, args.bind)
	if err != nil {
		return false, err
	}
	set, err := patch.render(target.model, target.alias, args.bind)
	if err != nil {
		return false, err
	}
	if len(args) > 65535 {
		return false, fmt.Errorf("%w: too many keyed update parameters", mink.ErrInvalidQuery)
	}
	query := "UPDATE " + table + " SET " + strings.Join(set, ", ") + " WHERE " + where
	return withMutationTx(ctx, target.exec, func(tx dbExecutor) (bool, error) {
		result, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return false, fmt.Errorf("mink/postgres: keyed update: %w", err)
		}
		count, err := result.RowsAffected()
		if err != nil {
			return false, fmt.Errorf("mink/postgres: keyed update count: %w", err)
		}
		if count > 1 {
			return false, fmt.Errorf("%w: expected a unique key", mink.ErrInvalidQuery)
		}
		return count == 1, nil
	})
}

type queuePatch struct {
	keys    []string
	lease   mink.LeaseFields
	changes []mink.Assignment
}

func (p queuePatch) keyGuard(target Relation, key map[string]string, guard Condition) (Condition, error) {
	if len(key) != len(p.keys) {
		return Condition{}, fmt.Errorf("%w: supply the complete key", mink.ErrInvalidQuery)
	}
	values := make(map[string]string, len(key))
	for name, value := range key {
		column, _, err := modelField(target.model, name)
		if err != nil {
			return Condition{}, err
		}
		values[column] = value
	}
	conditions := []Condition{guard}
	for _, column := range p.keys {
		if values[column] == "" {
			return Condition{}, fmt.Errorf("%w: missing or empty key %q", mink.ErrInvalidQuery, column)
		}
		conditions = append(conditions, Where(target.alias+"."+column, mink.FilterOpEq, values[column]))
	}
	return And(conditions...), nil
}

// Queue models must declare their complete key with pk tags.
func (r *PostgresRepository[T]) queueKeys() ([]string, error) {
	var keys []string
	for _, col := range r.tableSchema.Columns {
		if !col.PrimaryKey {
			continue
		}
		name, index, err := r.modelField(col.Name)
		if err != nil {
			return nil, err
		}
		field := r.modelType.Field(index)
		mapping, _ := parseFieldTag(field)
		if !mapping.PrimaryKey || mapping.Nullable || field.Type.Kind() != reflect.String || !queueString(mapping.SQLType) {
			return nil, fmt.Errorf("%w: queue keys require non-null text or UUID fields tagged pk", mink.ErrInvalidQuery)
		}
		keys = append(keys, name)
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("%w: missing queue key", mink.ErrInvalidQuery)
	}
	return keys, nil
}

func queueString(sqlType string) bool {
	name := strings.TrimSpace(sqlType)
	return strings.EqualFold(name, "text") || strings.EqualFold(name, "uuid")
}

func (r *PostgresRepository[T]) queuePatch(fields mink.LeaseFields, changes []mink.Assignment) (queuePatch, error) {
	keys, err := r.queueKeys()
	if err != nil {
		return queuePatch{}, err
	}
	patch := slices.Clone(changes)
	// Validate the full patch together, including generated lease columns,
	// to reject duplicate assignments even when different aliases are used.
	if fields != (mink.LeaseFields{}) {
		fields, err = r.leaseFields(fields)
		if err != nil {
			return queuePatch{}, err
		}
		_, i, err := r.modelField(fields.Token)
		if err != nil {
			return queuePatch{}, err
		}
		token, _ := parseFieldTag(r.modelType.Field(i))
		if !queueString(token.SQLType) {
			return queuePatch{}, fmt.Errorf("%w: a lease requires a text or UUID token", mink.ErrInvalidQuery)
		}
		patch = append(patch, mink.Set(fields.Token, nil), mink.Set(fields.Until, nil))
	}
	maskClocks(patch)
	set, err := mink.PrepareAssignments[T](keys[0], patch)
	if err != nil {
		return queuePatch{}, err
	}
	set = set[:len(changes)]
	if err := r.validateComputed(set); err != nil {
		return queuePatch{}, err
	}
	restoreClocks(set, changes)
	return queuePatch{keys: keys, lease: fields, changes: set}, nil
}

func (p queuePatch) render(model reflect.Type, alias string, bind func(any) string) ([]string, error) {
	return renderPatch(p.changes, model, alias, bind)
}

// maskClocks lets the shared validator check field names, types and duplicate
// assignments. renderPatch checks the PostgreSQL type and offset separately.
func maskClocks(patch []mink.Assignment) {
	for i, a := range patch {
		if _, ok := a.Value.(clockValue); ok {
			patch[i].Value = time.Time{}
		}
	}
}

func restoreClocks(set, original []mink.Assignment) {
	for i, a := range original {
		if clock, ok := a.Value.(clockValue); ok {
			set[i].Value = clock
		}
	}
}

func renderPatch(changes []mink.Assignment, model reflect.Type, alias string, bind func(any) string) ([]string, error) {
	out := make([]string, len(changes))
	for i, a := range changes {
		// Prepared assignments already carry canonical, unambiguous columns.
		// Quoted physical names need not be valid unquoted identifiers.
		if !catalogName(a.Field) {
			return nil, fmt.Errorf("%w: invalid patch column %q", mink.ErrInvalidQuery, a.Field)
		}
		clock, ok := a.Value.(clockValue)
		if !ok {
			out[i] = renderAssignment(a, alias, bind)
			continue
		}
		field, ok := mappedColumnField(model, a.Field)
		if !ok {
			return nil, fmt.Errorf("%w: unknown clock column %q", mink.ErrInvalidQuery, a.Field)
		}
		value, err := clock.sql(field, bind)
		if err != nil {
			return nil, err
		}
		if a.IfNull {
			value = "COALESCE(" + qualifiedColumn(alias, a.Field) + ", " + value + ")"
		}
		out[i] = quoteIdentifier(a.Field) + " = " + value
	}
	return out, nil
}
