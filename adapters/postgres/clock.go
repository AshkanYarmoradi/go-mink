package postgres

import (
	"fmt"
	"reflect"
	"time"

	mink "go-mink.dev"
)

// clockValue represents a PostgreSQL clock and an exact microsecond offset.
type clockValue struct {
	wall    bool
	offset  time.Duration
	invalid bool
}

// TransactionTime returns a timestamptz expression fixed at transaction start.
// It can be used in Where, InsertPlan rows and ClaimRows, UpdateKey and
// UpdateJoined assignments, and repository predicate updates.
func TransactionTime() clockValue { return clockValue{} }

// WallTime reads the PostgreSQL wall clock at evaluation time. Separate
// evaluations in the same statement may return different values.
func WallTime() clockValue { return clockValue{wall: true} }

// Add offsets the reading by a duration in whole microseconds.
func (c clockValue) Add(d time.Duration) clockValue {
	next := c.offset + d
	if d%time.Microsecond != 0 || (d > 0 && next < c.offset) || (d < 0 && next > c.offset) {
		c.invalid = true
	}
	c.offset = next
	return c
}

func (c clockValue) sql(field reflect.StructField, bind func(any) string) (string, error) {
	expr := "pg_catalog.transaction_timestamp()"
	if c.wall {
		expr = "pg_catalog.clock_timestamp()"
	}
	return c.offsetSQL(expr, field, bind)
}

func (c clockValue) offsetSQL(expr string, field reflect.StructField, bind func(any) string) (string, error) {
	if scalarType(field.Type) != reflect.TypeFor[time.Time]() || comparisonFamily(field) != "TIMESTAMPTZ" {
		return "", fmt.Errorf("%w: server clock needs a timestamptz field", mink.ErrInvalidQuery)
	}
	// PostgreSQL multiplies intervals by a float8. Bound the factor to
	// exactly representable integers and use elapsed time, never calendar days.
	us := c.offset.Microseconds()
	if c.invalid || us < -(1<<53) || us > 1<<53 {
		return "", fmt.Errorf("%w: clock offset requires exact whole microseconds", mink.ErrInvalidQuery)
	}
	if us != 0 {
		expr = "(" + expr + " + " + bind(us) + "::bigint * INTERVAL '1 microsecond')"
	}
	return expr, nil
}
