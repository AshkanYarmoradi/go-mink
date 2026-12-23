package mink

import (
	"context"
	"fmt"
	"math"
	"reflect"
)

// ReturningUpdater applies a guarded patch and returns the persisted model
// from that operation. A missing row or rejected guard returns (nil, nil).
type ReturningUpdater[T any] interface {
	UpdateReturning(ctx context.Context, id string, guard Predicate, changes ...Assignment) (*T, error)
}

// IntegerExpression is the validated assignment operand seen by adapters.
// Maximum selects max(stored, Operand) instead of addition. Both operations
// read only the original value of the field being assigned.
type IntegerExpression struct {
	Operand int64
	Maximum bool
}

// Increment adds by to a signed integer column. NULL stays NULL. Overflow
// rejects the whole write. Use int16, int32, int (32-bit range), or int64.
func Increment(field string, by int64) Assignment {
	return Set(field, IntegerExpression{Operand: by})
}

// Maximum keeps the larger of the stored integer and value. NULL becomes value.
// The supported types and ranges are the same as for Increment.
func Maximum(field string, value int64) Assignment {
	return Set(field, IntegerExpression{Operand: value, Maximum: true})
}

func (f updateField) assignmentValue(a Assignment, insert bool) (any, error) {
	expr, computed := a.Value.(IntegerExpression)
	if insert && (computed || a.IfNull) {
		return nil, fmt.Errorf("%w: insert requires literal values", ErrInvalidQuery)
	}
	if !computed {
		return f.value(a.Value)
	}
	typ := f.typ
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	if a.IfNull || !fitsInteger(typ.Kind(), expr.Operand) {
		return nil, fmt.Errorf("%w: invalid integer operation on %q (%s)", ErrInvalidQuery, f.column, f.typ)
	}
	return expr, nil
}

func fitsInteger(kind reflect.Kind, n int64) bool {
	switch kind {
	case reflect.Int16:
		return n >= math.MinInt16 && n <= math.MaxInt16
	case reflect.Int32, reflect.Int:
		return n >= math.MinInt32 && n <= math.MaxInt32
	case reflect.Int64:
		return true
	}
	return false
}

func (e IntegerExpression) apply(field reflect.Value) error {
	current := reflect.Indirect(field)
	n := e.Operand
	if current.IsValid() {
		old := current.Int()
		if e.Maximum {
			n = max(old, n)
		} else {
			n += old
			if (e.Operand > 0 && n < old) || (e.Operand < 0 && n > old) {
				return fmt.Errorf("integer overflow")
			}
		}
	} else if !e.Maximum {
		return nil
	}
	// Stage a fresh pointer to avoid changing a stored row on bulk failure.
	if field.Kind() == reflect.Pointer {
		field.Set(reflect.New(field.Type().Elem()))
		field = field.Elem()
	}
	if !fitsInteger(field.Kind(), n) {
		return fmt.Errorf("integer overflow")
	}
	field.SetInt(n)
	return nil
}
