package rel

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/lib/pq"
)

// Source identifies a table or derived relation in one query scope.
// Reuse the same source when building column references.
type Source struct{ data *source }
type source struct {
	schema, table, alias string
	names                []string
	derived              *Query
	ordered              []string
	change               *Mutation
}

// Table identifies one physical table. An empty schema uses search_path.
// Names are exact, quoted PostgreSQL identifiers. The alias is required.
func Table(schema, name, alias string) Source {
	return Source{&source{schema: schema, table: name, alias: alias}}
}

// Col references one exact column of this source.
func (s Source) Col(name string) Expr {
	return newExpr(func(c *compiler) string {
		if s.data == nil || c.scope[s.data.alias] != s.data || (s.data.names != nil && !slices.Contains(s.data.names, name)) {
			return c.invalid("unknown column source")
		}
		return c.name(s.data.alias) + "." + c.name(name)
	})
}

// Columns returns references in scan order.
func (s Source) Columns(names ...string) []Expr {
	out := make([]Expr, len(names))
	for i, n := range names {
		out[i] = s.Col(n)
	}
	return out
}

// OrderedText expands an ordered text array as value and ordinal columns.
// Ordinals are one-based. Duplicate values retain their original positions.
func OrderedText(alias string, values []string) Source {
	return Source{&source{alias: alias, ordered: append([]string{}, values...), names: []string{"value", "ordinal"}}}
}

// Derived names the columns of a nested query in projection order.
func Derived(alias string, q Query, names ...string) Source {
	return Source{&source{alias: alias, derived: &q, names: slices.Clone(names)}}
}

// Join is a typed join built by Inner, Left or LeftLateral.
type Join struct {
	kind  string
	table Source
	on    Expr
}

// Inner keeps each matching pair.
func Inner(right Source, on Expr) Join { return Join{" JOIN ", right, on} }

// Left preserves unmatched left rows with null fields on the right.
func Left(right Source, on Expr) Join { return Join{" LEFT JOIN ", right, on} }

// LeftLateral lets a derived query reference earlier sources.
func LeftLateral(right Source, on Expr) Join { return Join{" LEFT JOIN LATERAL ", right, on} }

// Order defines an ordering expression with PostgreSQL's default null placement.
type Order struct {
	key  Expr
	desc bool
}

// Asc orders ascending with nulls last.
func Asc(e Expr) Order { return Order{key: e} }

// Desc orders descending with nulls first.
func Desc(e Expr) Order { return Order{key: e, desc: true} }

func (c *compiler) order(orders []Order) string {
	parts := make([]string, len(orders))
	for i, o := range orders {
		parts[i] = c.expr(o.key)
		if o.desc {
			parts[i] += " DESC"
		}
	}
	if len(parts) == 0 {
		return c.invalid("empty ordering")
	}
	return " ORDER BY " + strings.Join(parts, ", ")
}

// RowNumber ranks rows within each partition. Include a tie-breaker in order.
func RowNumber(partition Expr, order ...Order) Expr {
	order = slices.Clone(order)
	return newExpr(func(c *compiler) string {
		if c.locking {
			return c.invalid("cannot lock a window projection")
		}
		return "row_number() OVER (PARTITION BY " + c.expr(partition) + c.order(order) + ")"
	})
}

// Query projects explicit columns in one statement. Limit zero means unbounded.
// ForUpdate locks only the base table and requires a transaction on reads.
// SkipLocked excludes unavailable rows from that selection.
// Reuse the same Expr in GroupBy, Columns and Order for parameterized
// group keys so that PostgreSQL sees identical parameter references.
type Query struct {
	From                  Source
	Columns               []Expr
	Joins                 []Join
	Where                 Expr
	GroupBy               []Expr
	Order                 []Order
	Limit                 int
	ForUpdate, SkipLocked bool
}

// Scalar embeds one column as a subquery. PostgreSQL reports multiple rows.
func Scalar(q Query) Expr {
	return newExpr(func(c *compiler) string {
		if len(q.Columns) != 1 {
			return c.invalid("expected one projected column")
		}
		return "(" + c.selectQuery(q, nil) + ")"
	})
}

// Exists tests a correlated query without multiplying outer rows.
func Exists(q Query) Expr {
	if len(q.Columns) == 0 {
		q.Columns = []Expr{fixed("1")}
	}
	return newExpr(func(c *compiler) string { return "EXISTS (" + c.selectQuery(q, nil) + ")" })
}

func (c *compiler) enter(s Source) string {
	if s.data == nil || c.scope[s.data.alias] != nil {
		return c.invalid("missing or duplicate source alias")
	}
	if c.conflict != nil && s.data.alias == "excluded" {
		return c.invalid("reserved conflict alias")
	}
	c.scope[s.data.alias] = s.data
	return c.name(s.data.alias)
}

func (c *compiler) physical(s *source) string {
	if s == nil || s.table == "" {
		return c.invalid("expected a physical table")
	}
	if s.schema != "" {
		return c.name(s.schema) + "." + c.name(s.table)
	}
	return c.name(s.table)
}

func (c *compiler) from(src Source, lateral bool, change *source) string {
	s := src.data
	if s == nil {
		return c.invalid("missing source")
	}
	if lateral && s.derived == nil {
		return c.invalid("lateral join requires a derived source")
	}
	switch {
	case s.derived != nil:
		if len(s.names) == 0 || len(s.names) != len(s.derived.Columns) {
			return c.invalid("derived column count")
		}
		previous := c.scope
		if !lateral {
			c.scope = nil
		}
		sub := c.selectQuery(*s.derived, nil)
		c.scope = previous
		return "(" + sub + ") AS " + c.enter(src) + "(" + c.names(s.names) + ")"
	case s.ordered != nil:
		return "unnest(" + c.bind(pq.Array(s.ordered)) + "::text[]) WITH ORDINALITY AS " + c.enter(src) + "(" + c.names(s.names) + ")"
	case s.change != nil:
		if change != s {
			return c.invalid("changed rows require a dependent insert")
		}
		return c.enter(src)
	default:
		if s.schema == "" && c.ctes[s.table] {
			return c.invalid("unqualified source hidden by common table expression")
		}
		return c.physical(s) + " AS " + c.enter(src)
	}
}

// selectQuery renders FROM first to validate the scope of every projection.
// Parameter numbering is independent of the order of the clauses.
func (c *compiler) selectQuery(q Query, change *source) string {
	if c.err != nil {
		return ""
	}
	if c.depth >= maxPlanDepth {
		return c.invalid("plan nesting exceeds limit")
	}
	c.depth++
	locked, groups := c.locking, c.groups
	c.locking, c.groups = q.ForUpdate, nil
	defer func() { c.locking, c.groups = locked, groups }()
	prev := c.scope
	c.scope = maps.Clone(prev)
	if c.scope == nil {
		c.scope = make(map[string]*source)
	}
	defer func() { c.scope = prev; c.depth-- }()
	if q.Limit < 0 || (q.SkipLocked && !q.ForUpdate) {
		return c.invalid("invalid limit or lock")
	}
	var from strings.Builder
	if q.From.data != nil {
		from.WriteString(" FROM " + c.from(q.From, false, change))
	}
	for _, j := range q.Joins {
		if q.From.data == nil || j.kind == "" {
			return c.invalid("invalid join")
		}
		from.WriteString(j.kind + c.from(j.table, j.kind == " LEFT JOIN LATERAL ", nil))
		from.WriteString(" ON " + c.expr(j.on))
	}
	if len(q.GroupBy) > 0 {
		c.groups = make(map[Expr]groupKey, len(q.GroupBy))
		for _, key := range q.GroupBy {
			c.groups[key] = groupKey{}
		}
	}
	var b strings.Builder
	b.WriteString("SELECT " + c.list(q.Columns, ", ") + from.String())
	if q.Where.node != nil {
		b.WriteString(" WHERE " + c.expr(q.Where))
	}
	if len(q.GroupBy) > 0 {
		b.WriteString(" GROUP BY " + c.list(q.GroupBy, ", "))
	}
	if len(q.Order) > 0 {
		b.WriteString(c.order(q.Order))
	}
	if q.Limit > 0 {
		b.WriteString(" LIMIT " + c.bind(q.Limit))
	}
	if q.ForUpdate {
		if q.From.data == nil || q.From.data.table == "" || len(q.GroupBy) > 0 {
			return c.invalid("invalid lock target")
		}
		c.locked = true
		b.WriteString(" FOR UPDATE OF " + c.name(q.From.data.alias))
		if q.SkipLocked {
			b.WriteString(" SKIP LOCKED")
		}
	}
	return b.String()
}

// Scan scans the first row or returns sql.ErrNoRows.
func (q Query) Scan(ctx context.Context, db any, dest ...any) error {
	c := new(compiler)
	query := c.selectQuery(q, nil)
	return c.scan(ctx, db, query, len(q.Columns), dest, false)
}

// Rows returns an ordered or unordered result stream according to Query.Order.
// The caller must close the rows and check Rows.Err.
func (q Query) Rows(ctx context.Context, db any) (*Rows, error) {
	c := new(compiler)
	query := c.selectQuery(q, nil)
	conn, err := c.connection(db, false)
	if err != nil {
		return nil, err
	}
	rows, err := conn.QueryContext(ctx, query, c.args...)
	if err != nil {
		return nil, executionError(ctx, err)
	}
	return &Rows{ctx: ctx, rows: rows}, nil
}
