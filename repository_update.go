package mink

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"

	"go-mink.dev/internal/readmodel"
)

// ConditionalUpdater is an optional read-model repository capability.
// UpdateIf atomically applies only the listed assignments to an existing ID
// when all guards match. It returns true even for an accepted no-op and
// (false, nil) for a missing row or failed guard. It never inserts or retries.
//
// Supply at least one FilterOpEq (non-nil operand) or FilterOpIsNull (no
// operand) guard and at least one assignment. Use exact exported Go field
// names or mapped column names (mink tag, otherwise snake_case). Assigning
// the key or assigning the same column twice is invalid.
type ConditionalUpdater interface {
	UpdateIf(ctx context.Context, id string, guards []Filter, changes ...Assignment) (bool, error)
}

// Assignment describes one field to write in a guarded update.
type Assignment struct {
	Field  string
	Value  any
	IfNull bool // Only write if the current field is NULL.
}

// Set assigns value, including zero values and nil for pointer fields.
func Set(field string, value any) Assignment {
	return Assignment{Field: field, Value: value}
}

// SetIfNull assigns value only if the field is NULL at the time of the write.
func SetIfNull(field string, value any) Assignment {
	return Assignment{Field: field, Value: value, IfNull: true}
}

type updateField struct {
	column string
	index  int
	typ    reflect.Type
}

type updateModel struct {
	fields map[string]updateField
	keys   []string
}

var updateModels sync.Map // reflect.Type -> *updateModel

func updateModelFor(t reflect.Type) (*updateModel, error) {
	m, err := writeModelFor(t)
	if err == nil && len(m.keys) > 1 {
		return nil, fmt.Errorf("%w: a guarded update requires a single key", ErrInvalidQuery)
	}
	return m, err
}

func writeModelFor(t reflect.Type) (*updateModel, error) {
	if cached, ok := updateModels.Load(t); ok {
		return cached.(*updateModel), nil
	}
	if t.Kind() != reflect.Struct {
		return nil, fmt.Errorf("%w: a guarded update requires a struct model", ErrInvalidQuery)
	}
	m := &updateModel{fields: make(map[string]updateField)}
	for i := range t.NumField() {
		if err := m.addField(t.Field(i), i); err != nil {
			return nil, err
		}
	}
	updateModels.Store(t, m)
	return m, nil
}

func (m *updateModel) addField(f reflect.StructField, index int) error {
	column, skip := readmodel.ColumnName(f)
	if !f.IsExported() || skip {
		return nil
	}
	for _, name := range []string{f.Name, column} {
		if prev, ok := m.fields[name]; ok && prev.index != index {
			return fmt.Errorf("%w: ambiguous read-model field %q", ErrInvalidQuery, name)
		}
		m.fields[name] = updateField{column, index, f.Type}
	}
	_, options, _ := strings.Cut(f.Tag.Get("mink"), ",")
	if slices.Contains(strings.Split(options, ","), "pk") {
		m.keys = append(m.keys, column)
	}
	return nil
}

// PrepareConditionalUpdate validates an UpdateIf request for a repository
// adapter. It returns copies with canonical column names and operands of the
// model's field types. idColumn is the configured key column. A mink pk tag
// also protects the tagged field. Invalid requests wrap ErrInvalidQuery.
func PrepareConditionalUpdate[T any](idColumn string, guards []Filter, changes []Assignment) ([]Filter, []Assignment, error) {
	guard, err := UpdateIfPredicate(guards)
	if err != nil {
		return nil, nil, err
	}
	where, set, err := PreparePredicateUpdate[T](idColumn, guard, changes)
	if err != nil {
		return nil, nil, err
	}
	filters := make([]Filter, len(where.And))
	for i, child := range where.And {
		filters[i] = *child.Filter
	}
	return filters, set, nil
}

// PrepareAssignments validates a patch for adapters that compile their own
// guards. It normalizes values and field names, protecting the configured key
// and every field tagged pk, including composite keys. The adapter must still
// validate its guard and use the complete key.
func PrepareAssignments[T any](idColumn string, changes []Assignment) ([]Assignment, error) {
	m, err := writeModelFor(reflect.TypeFor[T]())
	if err != nil {
		return nil, err
	}
	if field, ok := m.fields[idColumn]; !ok || field.column != idColumn {
		return nil, fmt.Errorf("%w: unknown key column %q", ErrInvalidQuery, idColumn)
	}
	return m.prepareAssignments(changes, []string{idColumn}, false)
}

func (m *updateModel) prepareAssignments(changes []Assignment, protected []string, insert bool) ([]Assignment, error) {
	if len(changes) == 0 {
		return nil, fmt.Errorf("%w: an update requires assignments", ErrInvalidQuery)
	}
	set := slices.Clone(changes)
	seen := make(map[string]bool, len(set))
	for i, a := range set {
		field, ok := m.fields[a.Field]
		if !ok {
			return nil, fmt.Errorf("%w: unknown assignment field %q", ErrInvalidQuery, a.Field)
		}
		if !insert && (slices.Contains(protected, field.column) || slices.Contains(m.keys, field.column)) {
			return nil, fmt.Errorf("%w: cannot assign key %q", ErrInvalidQuery, a.Field)
		}
		if seen[field.column] {
			return nil, fmt.Errorf("%w: duplicate assignment to %q", ErrInvalidQuery, field.column)
		}
		seen[field.column] = true
		value, err := field.assignmentValue(a, insert)
		if err != nil {
			return nil, err
		}
		set[i].Field, set[i].Value = field.column, value
	}
	return set, nil
}

func (m *updateModel) prepareGuard(g Filter) (Filter, error) {
	field, ok := m.fields[g.Field]
	if !ok {
		return Filter{}, &UnknownFilterFieldError{Field: g.Field}
	}
	switch g.Op {
	case FilterOpEq, FilterOpNe, FilterOpLt, FilterOpLte, FilterOpGt, FilterOpGte:
		value, err := field.value(g.Value)
		if err != nil {
			return Filter{}, err
		}
		if isNilValue(value) {
			return Filter{}, fmt.Errorf("%w: use IS NULL for %q", ErrInvalidQuery, g.Field)
		}
		if g.Op != FilterOpEq && g.Op != FilterOpNe && !orderedUpdateValue(value) {
			return Filter{}, fmt.Errorf("%w: cannot order field %q", ErrInvalidQuery, g.Field)
		}
		g.Value = value
	case FilterOpIsNull, FilterOpIsNotNull:
		if g.Value != nil {
			return Filter{}, fmt.Errorf("%w: %s takes no value", ErrInvalidQuery, g.Op)
		}
	default:
		return Filter{}, fmt.Errorf("%w: unsupported update guard %q", ErrInvalidQuery, g.Op)
	}
	g.Field = field.column
	return g, nil
}

// Normalize pointers and integer widths without passing through float64.
// Assign a fresh pointer so a patch never writes through a shared pointee.
func (f updateField) value(value any) (any, error) {
	dst := reflect.New(f.typ).Elem()
	if value == nil || (reflect.TypeOf(value).AssignableTo(f.typ) && isNilValue(value)) {
		switch f.typ.Kind() {
		case reflect.Pointer, reflect.Map, reflect.Slice:
			return dst.Interface(), nil
		}
		return nil, fmt.Errorf("%w: cannot assign NULL to %q", ErrInvalidQuery, f.column)
	}
	src := reflect.Indirect(reflect.ValueOf(value))
	if !src.IsValid() {
		return nil, fmt.Errorf("%w: incompatible nil of type %T for %q", ErrInvalidQuery, value, f.column)
	}
	target := dst
	if dst.Kind() == reflect.Pointer {
		dst.Set(reflect.New(f.typ.Elem()))
		target = dst.Elem()
	}
	if target.Kind() == reflect.Interface || target.Kind() == reflect.Pointer {
		return nil, fmt.Errorf("%w: unsupported field type %s for %q", ErrInvalidQuery, f.typ, f.column)
	}
	switch {
	case src.Type().AssignableTo(target.Type()):
		target.Set(src)
	case src.CanInt() && target.CanInt() && !target.OverflowInt(src.Int()):
		target.SetInt(src.Int())
	case src.CanUint() && target.CanUint() && !target.OverflowUint(src.Uint()):
		target.SetUint(src.Uint())
	default:
		return nil, fmt.Errorf("%w: incompatible value of type %T for %q (%s)", ErrInvalidQuery, value, f.column, f.typ)
	}
	return dst.Interface(), nil
}

// UpdateIf checks the guards and applies the assignments under one write lock.
// The key extracted by the repository must remain unchanged.
func (r *InMemoryRepository[T]) UpdateIf(ctx context.Context, id string, guards []Filter, changes ...Assignment) (bool, error) {
	guard, err := UpdateIfPredicate(guards)
	if err != nil {
		return false, err
	}
	return r.UpdateWhere(ctx, id, guard, changes...)
}

var _ ConditionalUpdater = (*InMemoryRepository[any])(nil)
