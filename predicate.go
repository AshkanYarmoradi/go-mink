package mink

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"reflect"
	"slices"
	"time"
)

// GuardedUpdater applies a predicate and a patch atomically to one existing
// row. A missing row or a failed predicate returns false, nil.
type GuardedUpdater interface {
	UpdateWhere(ctx context.Context, id string, guard Predicate, changes ...Assignment) (bool, error)
}

// BulkUpdater atomically patches all matching rows and returns the affected
// count. Empty predicates and empty assignments are invalid.
type BulkUpdater interface {
	UpdateMany(ctx context.Context, guard Predicate, changes ...Assignment) (int64, error)
}

// Predicate is one comparison or a nonempty group of predicates. Exactly one
// of Filter, And and Or must be set. Use Where, And and Or to build a guard.
type Predicate struct {
	Filter *Filter
	And    []Predicate
	Or     []Predicate
}

// Where compares a mapped field to a value. Use nil only with FilterOpIsNull
// and FilterOpIsNotNull. Ordinary comparisons never match a NULL field.
func Where(field string, op FilterOp, value any) Predicate {
	return Predicate{Filter: &Filter{Field: field, Op: op, Value: value}}
}

// And requires every predicate in the group to match.
func And(guards ...Predicate) Predicate {
	return Predicate{And: slices.Clone(guards)}
}

// Or requires at least one predicate in the group to match.
func Or(guards ...Predicate) Predicate {
	return Predicate{Or: slices.Clone(guards)}
}

// UpdateIfPredicate converts the equality and NULL guards accepted by
// ConditionalUpdater to a conjunction. Adapters still validate field metadata
// and operands with PreparePredicateUpdate before writing.
func UpdateIfPredicate(guards []Filter) (Predicate, error) {
	if len(guards) == 0 {
		return Predicate{}, fmt.Errorf("%w: UpdateIf requires guards", ErrInvalidQuery)
	}
	group := make([]Predicate, len(guards))
	for i, g := range guards {
		if g.Op != FilterOpEq && g.Op != FilterOpIsNull {
			return Predicate{}, fmt.Errorf("%w: unsupported UpdateIf guard %q", ErrInvalidQuery, g.Op)
		}
		group[i] = Predicate{Filter: &g}
	}
	return Predicate{And: group}, nil
}

// PreparePredicateUpdate validates all branches and assignments for a
// repository adapter and returns copies with canonical column names.
// idColumn must be the configured key column of the struct model T.
func PreparePredicateUpdate[T any](idColumn string, guard Predicate, changes []Assignment) (Predicate, []Assignment, error) {
	m, err := keyedUpdateModel[T](idColumn)
	if err != nil {
		return Predicate{}, nil, err
	}
	return m.prepareUpdate(idColumn, guard, changes)
}

func keyedUpdateModel[T any](idColumn string) (*updateModel, error) {
	m, err := updateModelFor(reflect.TypeFor[T]())
	if err != nil {
		return nil, err
	}
	if field, ok := m.fields[idColumn]; !ok || field.column != idColumn {
		return nil, fmt.Errorf("%w: unknown key column %q", ErrInvalidQuery, idColumn)
	}
	return m, nil
}

func (m *updateModel) prepareUpdate(key string, guard Predicate, changes []Assignment) (Predicate, []Assignment, error) {
	// Bound traversal for cyclic or repeatedly shared groups. Reserve space
	// for assignments and the row ID within PostgreSQL's parameter limit.
	budget := 65535 - len(changes) - 1
	where, err := m.preparePredicate(guard, 0, &budget)
	if err != nil {
		return Predicate{}, nil, err
	}
	set, err := m.prepareAssignments(changes, []string{key}, false)
	return where, set, err
}

func (m *updateModel) preparePredicate(p Predicate, depth int, budget *int) (Predicate, error) {
	if depth > 64 || *budget <= 0 {
		return Predicate{}, fmt.Errorf("%w: update predicate is too large or deeply nested", ErrInvalidQuery)
	}
	*budget--
	if p.Filter != nil && p.And == nil && p.Or == nil {
		f, err := m.prepareGuard(*p.Filter)
		if err != nil {
			return Predicate{}, err
		}
		return Predicate{Filter: &f}, nil
	}
	if p.Filter != nil || (p.And != nil && p.Or != nil) || len(p.And)+len(p.Or) == 0 {
		return Predicate{}, fmt.Errorf("%w: expected one condition or a nonempty AND or OR group", ErrInvalidQuery)
	}

	children := p.And
	if p.Or != nil {
		children = p.Or
	}
	if len(children) > *budget {
		return Predicate{}, fmt.Errorf("%w: too many update conditions", ErrInvalidQuery)
	}
	group := make([]Predicate, len(children))
	for i, child := range children {
		next, err := m.preparePredicate(child, depth+1, budget)
		if err != nil {
			return Predicate{}, err
		}
		group[i] = next
	}
	if p.Or != nil {
		return Predicate{Or: group}, nil
	}
	return Predicate{And: group}, nil
}

func (m *updateModel) matches(v reflect.Value, p Predicate) bool {
	if f := p.Filter; f != nil {
		return matchesUpdateFilter(v.Field(m.fields[f.Field].index).Interface(), *f)
	}
	for _, child := range p.Or {
		if m.matches(v, child) {
			return true
		}
	}
	for _, child := range p.And {
		if !m.matches(v, child) {
			return false
		}
	}
	return p.And != nil
}

func matchesUpdateFilter(current any, f Filter) bool {
	if isNilValue(current) {
		return f.Op == FilterOpIsNull
	}
	switch f.Op {
	case FilterOpIsNull:
		return false
	case FilterOpIsNotNull:
		return true
	case FilterOpEq, FilterOpNe:
		if !orderedUpdateValue(f.Value) {
			return reflect.DeepEqual(current, f.Value) == (f.Op == FilterOpEq)
		}
	}
	order := compareUpdateValues(current, f.Value)
	switch f.Op {
	case FilterOpEq:
		return order == 0
	case FilterOpNe:
		return order != 0
	case FilterOpLt:
		return order < 0
	case FilterOpLte:
		return order <= 0
	case FilterOpGt:
		return order > 0
	case FilterOpGte:
		return order >= 0
	}
	return false
}

func orderedUpdateValue(value any) bool {
	v := reflect.Indirect(reflect.ValueOf(value))
	return v.CanInt() || v.CanUint() || v.CanFloat() || v.Kind() == reflect.String || v.Type() == reflect.TypeFor[time.Time]()
}

// Both operands have been normalized to the same field type. In particular,
// never compare adjacent integer versions through a floating-point conversion.
func compareUpdateValues(current, expected any) int {
	a := reflect.Indirect(reflect.ValueOf(current))
	b := reflect.Indirect(reflect.ValueOf(expected))
	switch {
	case a.CanInt():
		return cmp.Compare(a.Int(), b.Int())
	case a.CanUint():
		return cmp.Compare(a.Uint(), b.Uint())
	case a.CanFloat():
		// PostgreSQL orders NaN above all non-NaN values.
		if math.IsNaN(a.Float()) || math.IsNaN(b.Float()) {
			return -cmp.Compare(a.Float(), b.Float())
		}
		return cmp.Compare(a.Float(), b.Float())
	case a.Kind() == reflect.String:
		return cmp.Compare(a.String(), b.String())
	default:
		return a.Interface().(time.Time).Compare(b.Interface().(time.Time))
	}
}
