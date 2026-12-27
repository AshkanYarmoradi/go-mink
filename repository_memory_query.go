package mink

import (
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// validateFilterFields rejects a filter naming a field that does not exist on T,
// mirroring the postgres adapter's ErrUnknownFilterField guard so a typo cannot
// silently match nothing (or, in SQL, everything). Empty filter sets are the
// caller's explicit "match all" and are not validated.
func validateFilterFields[T any](filters []Filter) error {
	if len(filters) == 0 {
		return nil
	}
	t := reflect.TypeOf(new(T)).Elem()
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		// fieldValue cannot resolve a field on this type. Treating an
		// unresolved field as NULL could make DeleteMany match every row.
		return &UnknownFilterFieldError{Field: filters[0].Field}
	}
	idx := fieldIndexFor(t)
	for _, f := range filters {
		if _, ok := idx[f.Field]; ok {
			continue
		}
		if _, ok := idx[strings.ToLower(f.Field)]; ok {
			continue
		}
		return &UnknownFilterFieldError{Field: f.Field}
	}
	return nil
}

// matchingModels returns the stored models (by reference) that satisfy the
// query's filters. Filters are compiled once (regex/slice/bounds precomputed)
// before the model loop, so per-model evaluation is allocation-light. Callers
// hold at least an RLock.
func (r *InMemoryRepository[T]) matchingModels(query Query) ([]*T, error) {
	if err := validateFilterFields[T](query.Filters); err != nil {
		return nil, err
	}
	compiled, err := compileFilters(query.Filters)
	if err != nil {
		return nil, err
	}
	matched := make([]*T, 0, len(r.data))
	for _, model := range r.data {
		if matchesCompiled(model, compiled) {
			matched = append(matched, model)
		}
	}
	return matched, nil
}

// orderModels sorts models by the given OrderBy clauses, always falling back to
// the repository ID as a final tiebreaker so the order is deterministic (stable
// pagination). Sort keys are extracted once per model (decorate-sort-undecorate)
// instead of via reflection on every comparison.
func (r *InMemoryRepository[T]) orderModels(models []*T, orderBy []OrderBy) {
	if len(orderBy) == 0 {
		sort.SliceStable(models, func(i, j int) bool {
			return r.getID(models[i]) < r.getID(models[j])
		})
		return
	}

	type decorated struct {
		model *T
		keys  []interface{}
		id    string
	}
	dec := make([]decorated, len(models))
	for i, m := range models {
		keys := make([]interface{}, len(orderBy))
		for k, ob := range orderBy {
			keys[k], _ = fieldValue(m, ob.Field)
		}
		dec[i] = decorated{model: m, keys: keys, id: r.getID(m)}
	}

	sort.SliceStable(dec, func(i, j int) bool {
		for k, ob := range orderBy {
			cmp, ok := compareOrdered(dec[i].keys[k], dec[j].keys[k])
			if !ok || cmp == 0 {
				continue
			}
			if ob.Desc {
				return cmp > 0
			}
			return cmp < 0
		}
		return dec[i].id < dec[j].id // deterministic tiebreaker
	})

	for i := range dec {
		models[i] = dec[i].model
	}
}

// compiledFilter is a query Filter with its expensive parts precomputed once per
// query (the regexp for LIKE, the value slice for IN/NOT IN, the bounds for
// BETWEEN), so per-model evaluation does no compilation.
type compiledFilter struct {
	field string
	op    FilterOp
	value interface{}
	re    *regexp.Regexp // FilterOpLike
	set   []interface{}  // FilterOpIn / FilterOpNotIn
	lo    interface{}    // FilterOpBetween low bound
	hi    interface{}    // FilterOpBetween high bound
}

// compileFilters validates and precompiles the query filters once. It returns
// ErrInvalidQuery for structurally-invalid filters (non-string LIKE, non-slice
// or empty IN/NOT IN list, malformed BETWEEN, unknown operator) so the in-memory
// repository fails the same way the PostgreSQL repository does.
func compileFilters(filters []Filter) ([]compiledFilter, error) {
	compiled := make([]compiledFilter, len(filters))
	for i, f := range filters {
		cf := compiledFilter{field: f.Field, op: f.Op, value: f.Value}
		switch f.Op {
		case FilterOpEq, FilterOpNe, FilterOpGt, FilterOpGte, FilterOpLt, FilterOpLte,
			FilterOpContains, FilterOpIsNull, FilterOpIsNotNull:
			// no precomputation required
		case FilterOpLike:
			pattern, ok := f.Value.(string)
			if !ok {
				return nil, fmt.Errorf("%w: LIKE requires a string value", ErrInvalidQuery)
			}
			re, err := compileLike(pattern)
			if err != nil {
				return nil, err
			}
			cf.re = re
		case FilterOpContainsIgnoreCase:
			needle, ok := f.Value.(string)
			if !ok {
				return nil, fmt.Errorf("%w: %s requires a string value", ErrInvalidQuery, f.Op)
			}
			cf.value = strings.ToLower(needle)
		case FilterOpIn, FilterOpNotIn:
			items, err := toSlice(f.Value)
			if err != nil {
				return nil, fmt.Errorf("%w: %s requires a slice value", ErrInvalidQuery, f.Op)
			}
			if len(items) == 0 {
				return nil, fmt.Errorf("%w: %s requires a non-empty slice", ErrInvalidQuery, f.Op)
			}
			cf.set = items
		case FilterOpBetween:
			items, err := toSlice(f.Value)
			if err != nil || len(items) != 2 {
				return nil, fmt.Errorf("%w: BETWEEN requires a [low, high] value", ErrInvalidQuery)
			}
			cf.lo, cf.hi = items[0], items[1]
		default:
			return nil, fmt.Errorf("%w: unsupported filter operator %q", ErrInvalidQuery, f.Op)
		}
		compiled[i] = cf
	}
	return compiled, nil
}

// matchesCompiled reports whether a model satisfies all compiled filters (AND).
func matchesCompiled[T any](model *T, filters []compiledFilter) bool {
	for i := range filters {
		if !matchCompiled(model, filters[i]) {
			return false
		}
	}
	return true
}

// matchCompiled evaluates a single precompiled filter against a model.
func matchCompiled[T any](model *T, cf compiledFilter) bool {
	val, found := fieldValue(model, cf.field)

	switch cf.op {
	case FilterOpIsNull:
		return !found || isNilValue(val)
	case FilterOpIsNotNull:
		return found && !isNilValue(val)
	}

	if !found {
		// Missing field: only "not equal" is satisfiable.
		return cf.op == FilterOpNe
	}

	switch cf.op {
	case FilterOpEq:
		return valuesEqual(val, cf.value)
	case FilterOpNe:
		return !valuesEqual(val, cf.value)
	case FilterOpGt, FilterOpGte, FilterOpLt, FilterOpLte:
		cmp, ok := compareOrdered(val, cf.value)
		if !ok {
			return false
		}
		switch cf.op {
		case FilterOpGt:
			return cmp > 0
		case FilterOpGte:
			return cmp >= 0
		case FilterOpLt:
			return cmp < 0
		default: // FilterOpLte
			return cmp <= 0
		}
	case FilterOpIn, FilterOpNotIn:
		in := false
		for _, item := range cf.set {
			if valuesEqual(val, item) {
				in = true
				break
			}
		}
		if cf.op == FilterOpIn {
			return in
		}
		return !in
	case FilterOpLike:
		s, ok := val.(string)
		if !ok {
			return false
		}
		return cf.re.MatchString(s)
	case FilterOpContains:
		ok, _ := matchContains(val, cf.value)
		return ok
	case FilterOpContainsIgnoreCase:
		text := reflect.Indirect(reflect.ValueOf(val))
		return text.Kind() == reflect.String && strings.Contains(strings.ToLower(text.String()), cf.value.(string))
	case FilterOpBetween:
		lo, lok := compareOrdered(val, cf.lo)
		hi, hok := compareOrdered(val, cf.hi)
		if !lok || !hok {
			return false
		}
		return lo >= 0 && hi <= 0
	default:
		return false
	}
}

// fieldIndexCache memoizes the field-name → index-path map per struct type so
// fieldValue does not re-walk struct tags/fields on every access.
var fieldIndexCache sync.Map // map[reflect.Type]map[string][]int

func fieldIndexFor(t reflect.Type) map[string][]int {
	if cached, ok := fieldIndexCache.Load(t); ok {
		return cached.(map[string][]int)
	}
	m := make(map[string][]int)
	buildFieldIndex(t, m)
	fieldIndexCache.Store(t, m)
	return m
}

// buildFieldIndex populates m with lookup keys (JSON tag and lower-cased field
// name) → field index path, including promoted fields from embedded (anonymous)
// structs. It walks the embedding tree breadth-first by depth so that a
// shallower field always wins over a more deeply-embedded field with the same
// key, mirroring Go/JSON field promotion (the outer field shadows the embedded
// one). Among fields at the same depth, earlier declaration order wins.
func buildFieldIndex(root reflect.Type, m map[string][]int) {
	type node struct {
		t      reflect.Type
		prefix []int
	}
	level := []node{{t: root}}
	for len(level) > 0 {
		var nextLevel []node
		for _, n := range level {
			for i := 0; i < n.t.NumField(); i++ {
				sf := n.t.Field(i)
				idx := make([]int, len(n.prefix)+1)
				copy(idx, n.prefix)
				idx[len(n.prefix)] = i

				if sf.Anonymous {
					ft := sf.Type
					for ft.Kind() == reflect.Pointer {
						ft = ft.Elem()
					}
					if ft.Kind() == reflect.Struct {
						// Descend into the embedded struct on the next (deeper) pass.
						nextLevel = append(nextLevel, node{t: ft, prefix: idx})
						continue
					}
				}
				if sf.PkgPath != "" {
					continue // unexported
				}
				if tag := strings.Split(sf.Tag.Get("json"), ",")[0]; tag != "" && tag != "-" {
					if _, exists := m[tag]; !exists {
						m[tag] = idx
					}
				}
				if lname := strings.ToLower(sf.Name); lname != "" {
					if _, exists := m[lname]; !exists {
						m[lname] = idx
					}
				}
			}
		}
		level = nextLevel
	}
}

// fieldValue extracts a field value from a struct by name, matching the JSON tag
// first and then the Go field name case-insensitively, including promoted fields
// from embedded structs. The model may be a pointer.
func fieldValue(model interface{}, field string) (interface{}, bool) {
	v := reflect.ValueOf(model)
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return nil, false
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return nil, false
	}

	idxMap := fieldIndexFor(v.Type())
	idx, ok := idxMap[field]
	if !ok {
		idx, ok = idxMap[strings.ToLower(field)]
	}
	if !ok {
		return nil, false
	}
	return fieldByIndexPath(v, idx)
}

// fieldByIndexPath follows an index path (descending through embedded structs),
// returning false if a nil embedded pointer is encountered along the way.
func fieldByIndexPath(v reflect.Value, idx []int) (interface{}, bool) {
	for _, i := range idx {
		for v.Kind() == reflect.Pointer {
			if v.IsNil() {
				return nil, false
			}
			v = v.Elem()
		}
		v = v.Field(i)
	}
	return v.Interface(), true
}

// valuesEqual compares two values for equality, normalizing numeric types.
func valuesEqual(a, b interface{}) bool {
	if cmp, ok := compareOrdered(a, b); ok {
		return cmp == 0
	}
	return reflect.DeepEqual(a, b)
}

// compareOrdered compares two values, returning -1/0/1 and whether the
// comparison is defined. Numbers (cross int/uint/float), strings, and time.Time
// are supported.
func compareOrdered(a, b interface{}) (int, bool) {
	if at, ok := a.(time.Time); ok {
		if bt, ok := toTime(b); ok {
			switch {
			case at.Before(bt):
				return -1, true
			case at.After(bt):
				return 1, true
			default:
				return 0, true
			}
		}
		return 0, false
	}

	if af, ok := toFloat(a); ok {
		if bf, ok := toFloat(b); ok {
			switch {
			case af < bf:
				return -1, true
			case af > bf:
				return 1, true
			default:
				return 0, true
			}
		}
		return 0, false
	}

	as, aok := a.(string)
	bs, bok := b.(string)
	if aok && bok {
		return strings.Compare(as, bs), true
	}

	return 0, false
}

// toFloat converts a numeric value to float64.
func toFloat(v interface{}) (float64, bool) {
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return float64(rv.Int()), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return float64(rv.Uint()), true
	case reflect.Float32, reflect.Float64:
		return rv.Float(), true
	default:
		return 0, false
	}
}

// toTime converts a value to time.Time if possible.
func toTime(v interface{}) (time.Time, bool) {
	if t, ok := v.(time.Time); ok {
		return t, true
	}
	return time.Time{}, false
}

// toSlice converts an interface holding a slice/array into a []interface{}.
func toSlice(v interface{}) ([]interface{}, error) {
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array {
		return nil, fmt.Errorf("value of kind %s is not a slice", rv.Kind())
	}
	out := make([]interface{}, rv.Len())
	for i := 0; i < rv.Len(); i++ {
		out[i] = rv.Index(i).Interface()
	}
	return out, nil
}

// matchContains tests substring (for strings) or membership (for slices).
func matchContains(val, target interface{}) (bool, error) {
	if s, ok := val.(string); ok {
		if sub, ok := target.(string); ok {
			return strings.Contains(s, sub), nil
		}
		return false, nil
	}
	if items, err := toSlice(val); err == nil {
		for _, item := range items {
			if valuesEqual(item, target) {
				return true, nil
			}
		}
		return false, nil
	}
	return false, nil
}

// compileLike compiles a SQL LIKE pattern (% = any sequence, _ = any single
// char) into an anchored, case-sensitive regexp. The (?s) flag makes `.` match
// newlines, matching SQL LIKE semantics on multi-line values.
func compileLike(pattern string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("(?s)^")
	for _, r := range pattern {
		switch r {
		case '%':
			b.WriteString(".*")
		case '_':
			b.WriteString(".")
		default:
			b.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		return nil, fmt.Errorf("%w: invalid LIKE pattern: %v", ErrInvalidQuery, err)
	}
	return re, nil
}
