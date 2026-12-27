package mink

import (
	"context"
	"errors"
	"fmt"
	"reflect"
)

// Repository errors
var (
	// ErrNotFound indicates the requested entity was not found.
	ErrNotFound = errors.New("mink: not found")

	// ErrAlreadyExists indicates the entity already exists.
	ErrAlreadyExists = errors.New("mink: already exists")

	// ErrInvalidQuery indicates the query is invalid.
	ErrInvalidQuery = errors.New("mink: invalid query")

	// ErrUnknownFilterField indicates a query filter names a field that does not
	// resolve to a known column / struct field. It wraps ErrInvalidQuery so a
	// non-empty filter set can never silently degrade to an unqualified match-all
	// (e.g. a mistyped field turning DeleteMany into a whole-table delete).
	ErrUnknownFilterField = fmt.Errorf("%w: filter names an unknown field", ErrInvalidQuery)
)

// UnknownFilterFieldError names the unresolved filter field. Both
// errors.Is(err, ErrUnknownFilterField) and errors.Is(err, ErrInvalidQuery) hold.
type UnknownFilterFieldError struct{ Field string }

func (e *UnknownFilterFieldError) Error() string {
	return fmt.Sprintf("mink: query filter names an unknown field %q", e.Field)
}

func (e *UnknownFilterFieldError) Is(target error) bool {
	return target == ErrUnknownFilterField || target == ErrInvalidQuery
}

// Unwrap returns the wrapped sentinel (itself wrapping ErrInvalidQuery), so errors.Is and
// errors.As traverse the chain to both ErrUnknownFilterField and ErrInvalidQuery.
func (e *UnknownFilterFieldError) Unwrap() error {
	return ErrUnknownFilterField
}

// ErrNullColumn indicates a stored SQL NULL was read into a non-pointer scalar
// field whose column is not declared `nullable`. errors.Is(err, ErrNullColumn)
// holds for a *NullColumnError; use errors.As to recover the column/field.
var ErrNullColumn = errors.New("mink: NULL read into a non-nullable scalar column")

// NullColumnError reports that a stored SQL NULL was read into a non-pointer
// scalar struct field whose column is NOT declared `nullable`. A column tagged
// `mink:"...,nullable"` reads a NULL as the field's Go zero value; this error is
// the actionable replacement for the driver's opaque "converting NULL to <type>
// is unsupported" when the tag is missing. Resolve it by tagging the field
// `nullable` (NULL -> zero value) or making it a pointer (NULL -> nil).
// errors.Is(err, ErrNullColumn) matches it; the underlying driver error is
// retrievable via errors.Unwrap.
type NullColumnError struct {
	Column string // SQL column that held NULL
	Field  string // destination struct field (empty if unresolved)
	GoType string // Go type of the field, e.g. "string" (empty if unresolved)
	Err    error  // underlying driver error
}

func (e *NullColumnError) Error() string {
	field := e.Field
	if field == "" {
		field = "?"
	}
	goType := e.GoType
	if goType == "" {
		goType = "a non-nullable scalar"
	}
	return fmt.Sprintf(
		"mink: column %q (field %s, %s) is NULL but not declared nullable; tag the field `mink:\"...,nullable\"` to read NULL as the zero value, or use a pointer field to read it as nil: %v",
		e.Column, field, goType, e.Err,
	)
}

// Is reports a match against the ErrNullColumn sentinel, so callers can write
// errors.Is(err, mink.ErrNullColumn) as well as errors.As for the details.
func (e *NullColumnError) Is(target error) bool {
	return target == ErrNullColumn
}

// Unwrap returns the underlying driver error so errors.Is/As can reach it.
func (e *NullColumnError) Unwrap() error {
	return e.Err
}

// ErrColumnValueRange indicates a non-NULL column value does not fit its
// destination struct field's numeric type — a value outside the field's range
// (e.g. beyond int8) or a negative value read into an unsigned field.
// errors.Is(err, ErrColumnValueRange) holds for a *ColumnValueRangeError.
var ErrColumnValueRange = errors.New("mink: column value out of range for destination field")

// ColumnValueRangeError reports that a non-NULL value read from a `nullable`
// scalar column overflows its destination field's Go type. The NULL-safe read
// path scans nullable integers/floats through a wide intermediate (int64 /
// float64) and copies the value back with reflection, which would otherwise
// silently truncate or wrap an out-of-range value; this error preserves the
// fail-loud behavior database/sql applies on a direct scan. Widen the field
// type (e.g. int8 -> int32, or a signed type for a value that can be negative)
// to resolve it.
type ColumnValueRangeError struct {
	Column string // SQL column
	Field  string // destination struct field (empty if unresolved)
	GoType string // Go type of the field (empty if unresolved)
	Value  string // the out-of-range value as read from the column
}

func (e *ColumnValueRangeError) Error() string {
	field := e.Field
	if field == "" {
		field = "?"
	}
	goType := e.GoType
	if goType == "" {
		goType = "the field type"
	}
	return fmt.Sprintf(
		"mink: column %q value %s is out of range for field %s (%s); widen the destination field type",
		e.Column, e.Value, field, goType,
	)
}

// Is reports a match against the ErrColumnValueRange sentinel.
func (e *ColumnValueRangeError) Is(target error) bool {
	return target == ErrColumnValueRange
}

// Unwrap returns the ErrColumnValueRange sentinel.
func (e *ColumnValueRangeError) Unwrap() error {
	return ErrColumnValueRange
}

// ReadModelRepository provides generic CRUD operations for read models.
// T is the read model type.
type ReadModelRepository[T any] interface {
	// Get retrieves a read model by ID.
	// Returns ErrNotFound if not found.
	Get(ctx context.Context, id string) (*T, error)

	// GetMany retrieves multiple read models by their IDs.
	// Missing IDs are silently skipped.
	GetMany(ctx context.Context, ids []string) ([]*T, error)

	// Find queries read models with the given criteria.
	Find(ctx context.Context, query Query) ([]*T, error)

	// FindOne returns the first read model matching the query.
	// Returns ErrNotFound if no match.
	FindOne(ctx context.Context, query Query) (*T, error)

	// Count returns the number of read models matching the query.
	Count(ctx context.Context, query Query) (int64, error)

	// Insert creates a new read model.
	// Returns ErrAlreadyExists if ID already exists.
	Insert(ctx context.Context, model *T) error

	// Update modifies an existing read model.
	// Returns ErrNotFound if not found.
	Update(ctx context.Context, id string, updateFn func(*T)) error

	// Upsert creates or updates a read model.
	Upsert(ctx context.Context, model *T) error

	// Delete removes a read model by ID.
	// Returns ErrNotFound if not found.
	Delete(ctx context.Context, id string) error

	// DeleteMany removes all read models matching the query.
	// Returns the number of deleted models.
	DeleteMany(ctx context.Context, query Query) (int64, error)

	// Clear removes all read models.
	Clear(ctx context.Context) error
}

// Query represents a query for read models.
type Query struct {
	// Filters to apply.
	Filters []Filter

	// Ordering criteria.
	OrderBy []OrderBy

	// Maximum number of results to return.
	// 0 means no limit.
	Limit int

	// Number of results to skip.
	Offset int

	// IncludeCount includes the total count in paginated results.
	IncludeCount bool
}

// NewQuery creates a new empty Query.
func NewQuery() *Query {
	return &Query{}
}

// Where adds a filter condition.
func (q *Query) Where(field string, op FilterOp, value interface{}) *Query {
	q.Filters = append(q.Filters, Filter{
		Field: field,
		Op:    op,
		Value: value,
	})
	return q
}

// And is an alias for Where for readability.
func (q *Query) And(field string, op FilterOp, value interface{}) *Query {
	return q.Where(field, op, value)
}

// OrderByAsc adds ascending order.
func (q *Query) OrderByAsc(field string) *Query {
	q.OrderBy = append(q.OrderBy, OrderBy{
		Field: field,
		Desc:  false,
	})
	return q
}

// OrderByDesc adds descending order.
func (q *Query) OrderByDesc(field string) *Query {
	q.OrderBy = append(q.OrderBy, OrderBy{
		Field: field,
		Desc:  true,
	})
	return q
}

// WithLimit sets the maximum number of results.
func (q *Query) WithLimit(limit int) *Query {
	q.Limit = limit
	return q
}

// WithOffset sets the number of results to skip.
func (q *Query) WithOffset(offset int) *Query {
	q.Offset = offset
	return q
}

// WithPagination sets limit and offset for pagination.
func (q *Query) WithPagination(page, pageSize int) *Query {
	q.Limit = pageSize
	q.Offset = (page - 1) * pageSize
	if q.Offset < 0 {
		q.Offset = 0
	}
	return q
}

// WithCount includes total count in results.
func (q *Query) WithCount() *Query {
	q.IncludeCount = true
	return q
}

// Build returns a copy of the query (useful for chaining).
func (q *Query) Build() Query {
	return *q
}

// Filter represents a query filter condition.
type Filter struct {
	// Field is the field name to filter on.
	Field string

	// Op is the comparison operator.
	Op FilterOp

	// Value is the value to compare against.
	Value interface{}
}

// FilterOp represents a filter operation.
type FilterOp string

const (
	// FilterOpEq matches equal values.
	FilterOpEq FilterOp = "="

	// FilterOpNe matches not equal values.
	FilterOpNe FilterOp = "!="

	// FilterOpGt matches greater than values.
	FilterOpGt FilterOp = ">"

	// FilterOpGte matches greater than or equal values.
	FilterOpGte FilterOp = ">="

	// FilterOpLt matches less than values.
	FilterOpLt FilterOp = "<"

	// FilterOpLte matches less than or equal values.
	FilterOpLte FilterOp = "<="

	// FilterOpIn matches any value in a list.
	FilterOpIn FilterOp = "IN"

	// FilterOpNotIn matches no value in a list.
	FilterOpNotIn FilterOp = "NOT IN"

	// FilterOpLike matches using SQL LIKE pattern.
	FilterOpLike FilterOp = "LIKE"

	// FilterOpIsNull matches null values.
	FilterOpIsNull FilterOp = "IS NULL"

	// FilterOpIsNotNull matches non-null values.
	FilterOpIsNotNull FilterOp = "IS NOT NULL"

	// FilterOpContains matches values that contain the given value.
	// On JSONB columns it tests containment (the stored array or object
	// contains the value); on text columns it performs a case-sensitive
	// substring match with the value treated literally.
	FilterOpContains FilterOp = "CONTAINS"

	// FilterOpContainsIgnoreCase matches a literal substring in a text field.
	// The value must be a string. Case mapping follows the adapter and its locale.
	FilterOpContainsIgnoreCase FilterOp = "CONTAINS_IGNORE_CASE"

	// FilterOpBetween matches values between two bounds.
	FilterOpBetween FilterOp = "BETWEEN"
)

// OrderBy represents a sort order.
type OrderBy struct {
	// Field is the field name to sort by.
	Field string

	// Desc specifies descending order.
	Desc bool
}

// QueryResult contains query results with optional count.
type QueryResult[T any] struct {
	// Items contains the matching read models.
	Items []*T

	// TotalCount is the total number of matching items (before pagination).
	// Only populated if IncludeCount was true in the query.
	TotalCount int64

	// HasMore indicates if there are more results beyond the limit.
	HasMore bool
}

// ReadModelID is an interface for read models that can return their ID.
type ReadModelID interface {
	// GetID returns the read model's unique identifier.
	GetID() string
}

// isNilValue reports whether a reflected value is nil (pointer, interface, map, slice).
func isNilValue(val interface{}) bool {
	if val == nil {
		return true
	}
	rv := reflect.ValueOf(val)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice, reflect.Chan, reflect.Func:
		return rv.IsNil()
	default:
		return false
	}
}
