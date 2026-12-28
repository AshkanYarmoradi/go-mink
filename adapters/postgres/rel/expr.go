// Package rel builds single-statement PostgreSQL plans for set operations
// across physical tables. Prefer a repository for ordinary model operations.
// Plans accept exact identifiers and bound data, never caller-written SQL.
package rel

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	mink "go-mink.dev"
	"go-mink.dev/adapters/postgres"
)

// Expr is an opaque scalar expression. Its zero value omits an optional filter.
type Expr struct{ node *expression }

type expression struct{ build func(*compiler) string }

func newExpr(build func(*compiler) string) Expr {
	return Expr{node: &expression{build: build}}
}

const maxPlanDepth = 96

// A grouped expression must use the same parameter numbers wherever it
// appears in this SELECT. Keep its expansion cost in the plan budget.
type groupKey struct {
	sql      string
	children int
	height   int // deepest descendant relative to the group key
}

type compiler struct {
	args     []any
	groups   map[Expr]groupKey
	err      error
	scope    map[string]*source
	conflict *source
	locked   bool
	depth    int
	deepest  int
	nodes    int
	locking  bool
	ctes     map[string]bool
}

func (c *compiler) invalid(reason string) string {
	if c.err == nil {
		c.err = fmt.Errorf("%w: %s", mink.ErrInvalidQuery, reason)
	}
	return ""
}

func (c *compiler) name(name string) string {
	quoted, err := postgres.Ident(name).SQL()
	if err != nil {
		return c.invalid("invalid identifier")
	}
	return quoted
}

func (c *compiler) names(names []string) string {
	seen := make(map[string]bool, len(names))
	var parts []string
	for _, n := range names {
		if seen[n] {
			return c.invalid("duplicate column")
		}
		seen[n] = true
		parts = append(parts, c.name(n))
	}
	return strings.Join(parts, ", ")
}

func (c *compiler) bind(data any) string {
	if len(c.args) >= 65535 {
		return c.invalid("too many parameters")
	}
	c.args = append(c.args, data)
	return "$" + strconv.Itoa(len(c.args))
}

func (c *compiler) expr(e Expr) string {
	if c.err != nil {
		return ""
	}
	// Bound shared subexpressions as well as cyclic plans.
	key, grouped := c.groups[e]
	c.nodes += 1 + key.children
	if c.nodes > 131072 {
		return c.invalid("expression budget exceeded")
	}
	if e.node == nil {
		return c.invalid("missing expression")
	}
	if c.depth+key.height >= maxPlanDepth {
		return c.invalid("plan nesting exceeds limit")
	}
	c.deepest = max(c.deepest, c.depth+key.height)
	if key.sql != "" {
		return key.sql
	}
	before, outer := c.nodes, c.deepest
	if grouped {
		c.deepest = c.depth
	}
	c.depth++
	text := e.node.build(c)
	c.depth--
	if grouped {
		c.groups[e] = groupKey{sql: text, children: c.nodes - before, height: c.deepest - c.depth}
		c.deepest = max(c.deepest, outer)
	}
	return text
}

func (c *compiler) list(exprs []Expr, sep string) string {
	if len(exprs) == 0 {
		return c.invalid("empty expression list")
	}
	parts := make([]string, len(exprs))
	for i, x := range exprs {
		parts[i] = c.expr(x)
	}
	return strings.Join(parts, sep)
}

func fixed(s string) Expr { return newExpr(func(*compiler) string { return s }) }
func wrap(before string, e Expr, after string) Expr {
	return newExpr(func(c *compiler) string { return before + c.expr(e) + after })
}
func combine(before, sep, after string, values ...Expr) Expr {
	values = slices.Clone(values)
	return newExpr(func(c *compiler) string { return before + c.list(values, sep) + after })
}

// Value binds data as a driver parameter. Use IsNull to test SQL nulls.
func Value(data any) Expr { return newExpr(func(c *compiler) string { return c.bind(data) }) }

// Null is the SQL null literal.
func Null() Expr { return fixed("NULL") }

// TransactionTime returns the database transaction timestamp.
func TransactionTime() Expr { return fixed("CURRENT_TIMESTAMP") }

// WallTime samples the database wall clock at evaluation.
func WallTime() Expr { return fixed("clock_timestamp()") }

// And requires a nonempty conjunction.
func And(predicates ...Expr) Expr { return combine("(", " AND ", ")", predicates...) }

// Or requires a nonempty disjunction.
func Or(predicates ...Expr) Expr { return combine("(", " OR ", ")", predicates...) }

// Not negates a predicate, preserving unknown.
func Not(e Expr) Expr { return wrap("(NOT ", e, ")") }

// Eq compares two expressions for equality.
func (e Expr) Eq(other Expr) Expr { return combine("(", " = ", ")", e, other) }

// Ne compares two expressions for inequality.
func (e Expr) Ne(other Expr) Expr { return combine("(", " <> ", ")", e, other) }

// Lt tests strict less-than.
func (e Expr) Lt(other Expr) Expr { return combine("(", " < ", ")", e, other) }

// Le tests less-than or equal.
func (e Expr) Le(other Expr) Expr { return combine("(", " <= ", ")", e, other) }

// Gt tests strict greater-than.
func (e Expr) Gt(other Expr) Expr { return combine("(", " > ", ")", e, other) }

// Ge tests greater-than or equal.
func (e Expr) Ge(other Expr) Expr { return combine("(", " >= ", ")", e, other) }

// IsNull tests for SQL null.
func (e Expr) IsNull() Expr { return wrap("(", e, " IS NULL)") }

// IsNotNull tests for a present value.
func (e Expr) IsNotNull() Expr { return wrap("(", e, " IS NOT NULL)") }

// In binds a nonempty set of values without interpolating data.
func (e Expr) In(values ...any) Expr {
	args := make([]Expr, len(values))
	for i, v := range values {
		args[i] = Value(v)
	}
	return combine("(", " IN ", ")", e, combine("(", ", ", ")", args...))
}

// InQuery tests membership in a single-column query.
func (e Expr) InQuery(q Query) Expr { return combine("(", " IN ", ")", e, Scalar(q)) }

// Any matches a PostgreSQL array, supplied as a driver value.
func (e Expr) Any(array any) Expr {
	return combine("(", " = ", ")", e, wrap("ANY(", Value(array), ")"))
}

// StartsWith compares literal text prefixes without LIKE wildcards.
func (e Expr) StartsWith(prefix Expr) Expr { return combine("starts_with(", ", ", ")", e, prefix) }

// JSONText extracts an object field as text. Missing and JSON null yield SQL null.
func (e Expr) JSONText(key string) Expr {
	return combine("(", " ->> ", ")", e, wrap("", Value(key), "::text"))
}

// Add adds two expressions using PostgreSQL operand types.
func (e Expr) Add(other Expr) Expr { return combine("(", " + ", ")", e, other) }

// Sub subtracts using PostgreSQL operand types.
func (e Expr) Sub(other Expr) Expr { return combine("(", " - ", ")", e, other) }

// Mul multiplies using PostgreSQL operand types.
func (e Expr) Mul(other Expr) Expr { return combine("(", " * ", ")", e, other) }

// Numeric casts to unconstrained PostgreSQL numeric before further operations.
func Numeric(e Expr) Expr { return wrap("(", e, ")::numeric") }

// Int64 casts to PostgreSQL bigint, including its overflow checks.
func Int64(e Expr) Expr { return wrap("(", e, ")::bigint") }

// Round rounds to the nearest integer in the input type.
func Round(e Expr) Expr { return wrap("round(", e, ")") }

// Timestamp casts to timestamp with time zone in the session.
func Timestamp(e Expr) Expr { return wrap("(", e, ")::timestamptz") }

// Seconds builds a PostgreSQL interval using make_interval's float8 precision.
func Seconds(seconds float64) Expr { return wrap("make_interval(secs => ", Value(seconds), ")") }

// CalendarDays builds a calendar interval in the session's time zone.
func CalendarDays(days int) Expr { return wrap("make_interval(days => ", Value(days), ")") }

// DateBin aligns a timestamp to a fixed number of seconds from origin.
func DateBin(seconds int, at Expr, origin time.Time) Expr {
	return newExpr(func(c *compiler) string {
		if seconds <= 0 {
			return c.invalid("nonpositive window")
		}
		return c.expr(combine("date_bin(", ", ", ")", Seconds(float64(seconds)), at, Timestamp(Value(origin))))
	})
}

// Computed sets and ranks have no lockable base row in this query.
func unlocked(e Expr) Expr {
	return newExpr(func(c *compiler) string {
		if c.locking {
			return c.invalid("cannot lock an aggregate or window projection")
		}
		return c.expr(e)
	})
}

// Count counts all input rows.
func Count() Expr { return unlocked(fixed("count(*)")) }

// Sum computes the database sum, returning null over no rows.
func Sum(e Expr) Expr { return unlocked(wrap("sum(", e, ")")) }

// Min returns the minimum non-null input.
func Min(e Expr) Expr { return unlocked(wrap("min(", e, ")")) }

// Max returns the maximum non-null input.
func Max(e Expr) Expr { return unlocked(wrap("max(", e, ")")) }

// Greatest returns the greatest non-null argument, or null if all are null.
func Greatest(args ...Expr) Expr { return combine("GREATEST(", ", ", ")", args...) }

// Coalesce returns the first non-null argument.
func Coalesce(args ...Expr) Expr { return combine("COALESCE(", ", ", ")", args...) }

// Branch describes a matched condition and its result.
type Branch struct{ When, Then Expr }

// Case evaluates branches in order and returns otherwise when none match.
func Case(otherwise Expr, branches ...Branch) Expr {
	branches = slices.Clone(branches)
	return newExpr(func(c *compiler) string {
		if len(branches) == 0 {
			return c.invalid("empty case")
		}
		var b strings.Builder
		b.WriteString("CASE")
		for _, br := range branches {
			b.WriteString(" WHEN " + c.expr(br.When) + " THEN " + c.expr(br.Then))
		}
		return b.String() + " ELSE " + c.expr(otherwise) + " END"
	})
}
