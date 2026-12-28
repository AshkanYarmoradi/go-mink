package rel

import (
	"context"
	"database/sql"
	"slices"
	"strconv"
	"strings"
)

// Assignment sets a target column using the old row and bound values.
type Assignment struct {
	column string
	value  Expr
}

// Set names the column to replace.
func Set(column string, value Expr) Assignment { return Assignment{column, value} }

// Mutation is one statement. The caller owns any supplied transaction.
// Update and Delete require a predicate. Insert requires a matching projection.
type Mutation struct {
	kind      string
	target    Source
	where     Expr
	sets      []Assignment
	columns   []string
	query     Query
	conflict  *conflict
	returning []string
	effects   []Mutation
}

type conflict struct {
	keys  []string
	guard Expr
	sets  []Assignment
}

// Update changes all matching rows. Assignments see the pre-update values.
func Update(target Source, where Expr, sets ...Assignment) Mutation {
	return Mutation{kind: "UPDATE", target: target, where: where, sets: slices.Clone(sets)}
}

// Delete removes all matching rows.
func Delete(target Source, where Expr) Mutation {
	return Mutation{kind: "DELETE FROM", target: target, where: where}
}

// Insert projects a query into named columns, leaving omitted columns to their defaults.
func Insert(target Source, columns []string, query Query) Mutation {
	return Mutation{kind: "INSERT INTO", target: target, columns: slices.Clone(columns), query: query}
}

// OnConflict targets a unique key on an insert. With no assignments it
// does nothing on conflict. A zero guard allows an unconditional update.
func (m Mutation) OnConflict(keys []string, guard Expr, sets ...Assignment) Mutation {
	m.conflict = &conflict{slices.Clone(keys), guard, slices.Clone(sets)}
	return m
}

// Excluded references the proposed row in a conflict update.
func Excluded(name string) Expr {
	return newExpr(func(c *compiler) string {
		if c.conflict == nil {
			return c.invalid("excluded outside conflict update")
		}
		return "EXCLUDED." + c.name(name)
	})
}

// Returning selects the persisted columns of the affected rows in order.
func (m Mutation) Returning(columns ...string) Mutation {
	m.returning = append([]string{}, columns...)
	return m
}

// Changes exposes a mutation's returned rows as the source of a dependent
// insert. The dependent insert sees only the rows actually changed.
func Changes(alias string, m Mutation) Source {
	return Source{&source{alias: alias, names: m.returning, change: &m}}
}

// WithEffects adds independent data-changing CTEs sharing this statement's
// snapshot. They must touch disjoint rows. Execution order is unspecified.
// Only the main mutation contributes to the result.
func (m Mutation) WithEffects(effects ...Mutation) Mutation {
	m.effects = slices.Clone(effects)
	return m
}

func (c *compiler) assignments(sets []Assignment) string {
	if len(sets) == 0 {
		return c.invalid("empty assignment list")
	}
	seen := map[string]bool{}
	parts := make([]string, len(sets))
	for i, a := range sets {
		if seen[a.column] {
			return c.invalid("duplicate assignment")
		}
		seen[a.column] = true
		parts[i] = c.name(a.column) + " = " + c.expr(a.value)
	}
	return " SET " + strings.Join(parts, ", ")
}

func (c *compiler) onConflict(f *conflict, target *source) string {
	if f == nil {
		return ""
	}
	if len(f.keys) == 0 || target.alias == "excluded" {
		return c.invalid("invalid conflict target")
	}
	sql := " ON CONFLICT (" + c.names(f.keys) + ") DO "
	if len(f.sets) == 0 {
		if f.guard.node != nil {
			return c.invalid("guard without conflict update")
		}
		return sql + "NOTHING"
	}
	c.conflict = target
	defer func() { c.conflict = nil }()
	sql += "UPDATE" + c.assignments(f.sets)
	if f.guard.node != nil {
		sql += " WHERE " + c.expr(f.guard)
	}
	return sql
}

func (m Mutation) change() *source {
	if s := m.query.From.data; s != nil && s.change != nil {
		return s
	}
	return nil
}

func (c *compiler) body(m Mutation) string {
	if m.target.data == nil || m.kind == "" || (m.kind != "INSERT INTO" && m.conflict != nil) {
		return c.invalid("invalid mutation")
	}
	target := c.physical(m.target.data) + " AS " + c.name(m.target.data.alias)
	c.scope = map[string]*source{}
	sql := m.kind + " " + target
	if m.kind == "INSERT INTO" {
		if len(m.columns) == 0 || len(m.columns) != len(m.query.Columns) {
			return c.invalid("insert column count")
		}
		sql += " (" + c.names(m.columns) + ") " + c.selectQuery(m.query, m.change())
		c.enter(m.target)
		sql += c.onConflict(m.conflict, m.target.data)
	} else {
		c.enter(m.target)
		if m.kind == "UPDATE" {
			sql += c.assignments(m.sets)
		}
		sql += " WHERE " + c.expr(m.where)
	}
	if m.returning != nil {
		if len(m.returning) == 0 {
			return c.invalid("empty returning list")
		}
		sql += " RETURNING " + c.names(m.returning)
	}
	return sql
}

func (c *compiler) mutation(m Mutation) string {
	var ctes []string
	c.ctes = make(map[string]bool)
	for i, e := range m.effects {
		if e.returning != nil || len(e.effects) > 0 || e.change() != nil {
			return c.invalid("invalid independent mutation")
		}
		name := "mink_effect_" + strconv.Itoa(i)
		ctes = append(ctes, name+" AS ("+c.body(e)+")")
		c.ctes[name] = true
	}
	if s := m.change(); s != nil {
		if len(s.names) == 0 || len(s.change.effects) > 0 || s.change.change() != nil || strings.HasPrefix(s.alias, "mink_effect_") {
			return c.invalid("invalid dependent mutation")
		}
		ctes = append(ctes, c.name(s.alias)+" AS ("+c.body(*s.change)+")")
		c.ctes[s.alias] = true
	}
	prefix := ""
	if len(ctes) > 0 {
		prefix = "WITH " + strings.Join(ctes, ", ") + " "
	}
	return prefix + c.body(m)
}

// Exec runs a non-returning mutation. RowsAffected counts the main command.
func (m Mutation) Exec(ctx context.Context, db any) (sql.Result, error) {
	c := new(compiler)
	query := c.mutation(m)
	if m.returning != nil {
		c.invalid("use Scan with returning")
	}
	conn, err := c.connection(db, true)
	if err != nil {
		return nil, err
	}
	result, err := conn.ExecContext(ctx, query, c.args...)
	return result, executionError(ctx, err)
}

// Scan requires Returning. It scans the first returned row, or returns
// sql.ErrNoRows for a rejected guard or an empty source. A scan conversion
// failure does not roll back a write. Use a transaction if this is required.
func (m Mutation) Scan(ctx context.Context, db any, dest ...any) error {
	c := new(compiler)
	query := c.mutation(m)
	return c.scan(ctx, db, query, len(m.returning), dest, true)
}
