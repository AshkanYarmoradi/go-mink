package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strings"

	mink "go-mink.dev"
)

// Relation names a read model in a query. Use a repository's As method.
type Relation struct {
	queuePatch   func(mink.LeaseFields, []mink.Assignment) (queuePatch, error)
	prepareClaim func(mink.ClaimOptions) (claimPlan, error)
	alias        string
	table        string
	model        reflect.Type
	key          func() (string, error)
	db           *sql.DB
	exec         dbExecutor
	left         *Condition
}

// As assigns a query-local alias to this repository's table.
func (r *PostgresRepository[T]) As(alias string) Relation {
	return Relation{
		queuePatch:   r.queuePatch,
		prepareClaim: r.prepareClaim,
		alias:        alias, table: quoteQualifiedTable(r.config.schema, r.config.tableName),
		model: r.modelType, key: r.mutationKey, db: r.db, exec: r.db,
	}
}

// As binds the query to the caller's transaction when used as SelectQuery.From.
func (tr *TxRepository[T]) As(alias string) Relation {
	rel := tr.repo.As(alias)
	rel.exec = tr.tx
	return rel
}

// Join matches On, a qualified field of an earlier relation, to Table's
// configured primary key. Externally managed tables must enforce its uniqueness.
type Join struct {
	Table Relation
	On    string
}

// LeftJoin matches on to table's explicitly tagged single primary key. The
// optional filter (Condition{} for none) is part of ON. An unmatched row
// survives with NULLs for table's fields. Only read queries accept this join.
func LeftJoin(table Relation, on string, filter Condition) Join {
	table.left = &filter
	return Join{Table: table, On: on}
}

// Column refers to an alias-qualified model field on the right side of Where.
// An ordinary string in that position is always a bound value.
type Column string

// IsDistinctFrom compares nullable operands in Where. Two NULLs are equal,
// and exactly one NULL counts as a difference.
const IsDistinctFrom mink.FilterOp = "IS DISTINCT FROM"

// Condition represents a comparison, a group or an existence test.
type Condition struct {
	op       string
	filter   mink.Filter
	table    Relation
	children []Condition
}

// Where compares an alias-qualified model field with a value or Column.
// Use nil only with FilterOpIsNull and FilterOpIsNotNull.
// LIKE requires string fields mapped to PostgreSQL text or character types.
func Where(field string, op mink.FilterOp, value any) Condition {
	return Condition{op: "WHERE", filter: mink.Filter{Field: field, Op: op, Value: value}}
}

// And requires every condition in a nonempty group to match.
func And(conditions ...Condition) Condition {
	return Condition{op: "AND", children: slices.Clone(conditions)}
}

// Or requires at least one condition in a nonempty group to match.
func Or(conditions ...Condition) Condition {
	return Condition{op: "OR", children: slices.Clone(conditions)}
}

// Exists matches if any row in table satisfies where. The condition may
// reference outer aliases without multiplying the outer result rows.
func Exists(table Relation, where Condition) Condition {
	return Condition{op: "EXISTS", table: table, children: []Condition{where}}
}

// NotExists matches if no row in table satisfies where.
func NotExists(table Relation, where Condition) Condition {
	return Condition{op: "NOT EXISTS", table: table, children: []Condition{where}}
}

// SelectQuery describes a single SELECT. Fields maps every exported Go field
// of the result to an alias-qualified model field. The zero Where includes
// all rows. Limit zero means unbounded. Order is unspecified without OrderBy.
// Distinct keeps one row per projected tuple before ordering and limiting.
// In that mode each order field must be part of the projection.
type SelectQuery struct {
	From     Relation
	Fields   map[string]string
	Joins    []Join
	Where    Condition
	OrderBy  []mink.OrderBy
	Limit    int
	Distinct bool
}

// Select returns one projected struct per matching base row, optionally
// eliminating duplicate results with SelectQuery.Distinct. From owns the
// executor. Use repo.WithTx(tx).As(alias) to run in a caller-owned transaction.
// The caller owns commit, rollback and transaction retries.
func Select[R any](ctx context.Context, q SelectQuery) ([]R, error) {
	p, query, args, err := buildSelect[R](q)
	if err != nil {
		return nil, err
	}
	return selectRows[R](ctx, q.From.exec, p, query, args)
}

func buildSelect[R any](q SelectQuery) (projection, string, []any, error) {
	return buildPage[R](q, nil)
}

func buildPage[R any](q SelectQuery, before *seekPosition) (projection, string, []any, error) {
	var args parameters
	scope, from, where, err := compileRead(q, args.bind)
	if err != nil {
		return projection{}, "", nil, err
	}
	if before != nil {
		seek, err := before.predicate(scope, q, args.bind)
		if err != nil {
			return projection{}, "", nil, err
		}
		if where != "" {
			seek = "(" + where + ") AND " + seek
		}
		where = seek
	}
	p, err := makeProjection[R](scope, q.Fields)
	if err != nil {
		return projection{}, "", nil, err
	}
	prefix := "SELECT "
	var distinctColumns []string
	if q.Distinct {
		prefix = "SELECT DISTINCT "
		distinctColumns = p.columns
	}
	order, err := scope.orderBy(q.OrderBy, distinctColumns)
	if err != nil {
		return projection{}, "", nil, err
	}
	query := prefix + strings.Join(p.columns, ", ") + " FROM " + from
	if where != "" {
		query += " WHERE " + where
	}
	if order != "" {
		query += " ORDER BY " + order
	}
	if q.Limit < 0 {
		return projection{}, "", nil, fmt.Errorf("%w: negative select limit", mink.ErrInvalidQuery)
	}
	if q.Limit > 0 {
		query += " LIMIT " + args.bind(q.Limit)
	}
	return p, query, args, nil
}

type relationScope map[string]Relation

func (scope relationScope) add(from, table Relation) (string, error) {
	if table.left != nil {
		return "", fmt.Errorf("%w: left joins are only allowed in read query joins", mink.ErrInvalidQuery)
	}
	if table.model == nil || isValidIdentifier(table.alias) != "" {
		return "", fmt.Errorf("%w: invalid relation alias %q", mink.ErrInvalidQuery, table.alias)
	}
	if _, ok := scope[table.alias]; ok {
		return "", fmt.Errorf("%w: duplicate alias %q", mink.ErrInvalidQuery, table.alias)
	}
	tx, bound := table.exec.(*sql.Tx)
	if table.db != from.db || (bound && (tx == nil || tx != from.exec)) {
		return "", fmt.Errorf("%w: %q uses a different database or transaction", mink.ErrInvalidQuery, table.alias)
	}
	scope[table.alias] = table
	return table.table + " AS " + quoteIdentifier(table.alias), nil
}

func (scope relationScope) resolve(ref string) (string, reflect.Type, error) {
	return scope.resolveField(ref, modelField)
}

func (scope relationScope) resolveField(ref string, resolve func(reflect.Type, string) (string, int, error)) (string, reflect.Type, error) {
	name, field, err := scope.lookup(ref, resolve)
	return name, field.Type, err
}

func (scope relationScope) lookup(ref string, resolve func(reflect.Type, string) (string, int, error)) (string, reflect.StructField, error) {
	alias, field, ok := strings.Cut(ref, ".")
	rel, known := scope[alias]
	if !ok || !known {
		return "", reflect.StructField{}, &mink.UnknownFilterFieldError{Field: ref}
	}
	name, index, err := resolve(rel.model, field)
	if err != nil {
		return "", reflect.StructField{}, err
	}
	return quoteIdentifier(alias) + "." + quoteIdentifier(name), rel.model.Field(index), nil
}

func (scope relationScope) orderBy(order []mink.OrderBy, distinctColumns []string) (string, error) {
	parts := make([]string, len(order))
	for i, o := range order {
		field, _, err := scope.resolve(o.Field)
		if err != nil {
			return "", err
		}
		if distinctColumns != nil && !slices.Contains(distinctColumns, field) {
			return "", fmt.Errorf("%w: DISTINCT requires order field %q in the projection", mink.ErrInvalidQuery, o.Field)
		}
		parts[i] = field
		if o.Desc {
			parts[i] += " DESC"
		}
	}
	return strings.Join(parts, ", "), nil
}

// addJoin resolves the left side before adding the new alias. A SELECT uses
// the comparison in ON, while UPDATE ... FROM places it in WHERE.
func (scope relationScope) addJoin(from Relation, join Join) (string, string, error) {
	left, lt, err := scope.lookup(join.On, modelField)
	if err != nil {
		return "", "", err
	}
	table, err := scope.add(from, join.Table)
	if err != nil {
		return "", "", err
	}
	key, err := join.Table.key()
	if err != nil {
		return "", "", err
	}
	right, rt, err := scope.lookup(join.Table.alias+"."+key, modelField)
	if err != nil {
		return "", "", err
	}
	if !comparableColumns(lt, rt) {
		return "", "", fmt.Errorf("%w: incompatible join on %q", mink.ErrInvalidQuery, join.On)
	}
	return table, left + " = " + right, nil
}

// Keep the table, eligibility and ordering separate so a locking SELECT
// can use the same validated expressions as a read.
func compileRelations(from Relation, joins []Join, where Condition, bind func(any) string) (relationScope, string, string, error) {
	return relationSQL(from, joins, where, bind, false)
}

func compileRead(q SelectQuery, bind func(any) string) (relationScope, string, string, error) {
	return relationSQL(q.From, q.Joins, q.Where, bind, true)
}

func relationSQL(from Relation, joins []Join, where Condition, bind func(any) string, allowLeft bool) (relationScope, string, string, error) {
	scope := make(relationScope)
	table, err := scope.add(from, from)
	if err != nil {
		return nil, "", "", err
	}
	var source strings.Builder
	source.WriteString(table)
	// Leave room for a tuple cursor and limit, or the three lease arguments.
	builder := conditionBuilder{from: from, bind: bind, budget: 65535 - 3}
	for _, join := range joins {
		part, err := builder.joinSQL(scope, join, allowLeft)
		if err != nil {
			return nil, "", "", err
		}
		source.WriteString(part)
	}
	var predicate string
	if where.op != "" {
		predicate, err = builder.render(scope, where, 0)
	}
	return scope, source.String(), predicate, err
}

func (b *conditionBuilder) joinSQL(scope relationScope, join Join, allowLeft bool) (string, error) {
	rel := join.Table
	if allowLeft && rel.left != nil {
		if _, err := rel.declaredKey(); err != nil {
			return "", err
		}
		// Only the read compiler consumes the marker. In other paths add
		// rejects it, including on From and inside nested existence tests.
		join.Table.left = nil
	}
	table, on, err := scope.addJoin(b.from, join)
	if err != nil {
		return "", err
	}
	if rel.left == nil {
		return " JOIN " + table + " ON " + on, nil
	}
	scope[rel.alias] = rel // retain optionality when checking projections
	if rel.left.op != "" {
		filter, err := b.render(scope, *rel.left, 0)
		if err != nil {
			return "", err
		}
		on += " AND (" + filter + ")"
	}
	return " LEFT JOIN " + table + " ON " + on, nil
}

type conditionBuilder struct {
	from   Relation
	bind   func(any) string
	budget int
}

func (b *conditionBuilder) render(scope relationScope, c Condition, depth int) (string, error) {
	b.budget--
	if depth > 64 || b.budget < 0 || len(c.children) > b.budget {
		return "", fmt.Errorf("%w: condition is too large or deeply nested", mink.ErrInvalidQuery)
	}
	switch c.op {
	case "WHERE":
		return scope.comparison(c.filter, b.bind)
	case "EXISTS", "NOT EXISTS":
		inner := maps.Clone(scope)
		table, err := inner.add(b.from, c.table)
		if err != nil {
			return "", err
		}
		where, err := b.render(inner, c.children[0], depth+1)
		if err != nil {
			return "", err
		}
		return c.op + " (SELECT 1 FROM " + table + " WHERE " + where + ")", nil
	case "AND", "OR":
		if len(c.children) == 0 {
			return "", fmt.Errorf("%w: empty %s group", mink.ErrInvalidQuery, c.op)
		}
		children := make([]string, len(c.children))
		for i, child := range c.children {
			expr, err := b.render(scope, child, depth+1)
			if err != nil {
				return "", err
			}
			children[i] = expr
		}
		return "(" + strings.Join(children, " "+c.op+" ") + ")", nil
	default:
		return "", fmt.Errorf("%w: missing condition", mink.ErrInvalidQuery)
	}
}

var likeColumnType = regexp.MustCompile(`(?i)^(?:text|citext|(?:varchar|char|character(?:\s+varying)?|bpchar)(?:\s*\(\s*[1-9][0-9]*\s*\))?)$`)

// Precision changes storage and rounding, but leaves comparison operators intact.
const timestampPrecision = `(?:\s*\(\s*[0-6]\s*\))?`

var localTimestampType = regexp.MustCompile(`^TIMESTAMP` + timestampPrecision + `(?:\s+WITHOUT\s+TIME\s+ZONE)?$`)
var zonedTimestampType = regexp.MustCompile(`^(?:TIMESTAMPTZ` + timestampPrecision + `|TIMESTAMP` + timestampPrecision + `\s+WITH\s+TIME\s+ZONE)$`)
var numericColumnType = regexp.MustCompile(`^(?:NUMERIC|DECIMAL)(?:\s*\(\s*(?:[1-9][0-9]{0,2}|1000)\s*\))?$`)

// Group SQL types whose comparisons preserve key uniqueness. Converting
// local timestamps across a daylight-saving gap or rounding exact numbers
// to floats can make two distinct primary keys equal to one joined value.
func comparisonFamily(field reflect.StructField) string {
	mapping, _ := parseFieldTag(field)
	name := strings.ToUpper(strings.TrimSpace(mapping.SQLType))
	if likeColumnType.MatchString(name) {
		return "TEXT"
	}
	if zonedTimestampType.MatchString(name) {
		return "TIMESTAMPTZ"
	}
	if name == "DATE" || localTimestampType.MatchString(name) {
		return "TIMESTAMP"
	}
	if numericColumnType.MatchString(name) {
		return "NUMERIC"
	}
	switch name {
	case "SMALLINT", "INT2", "INTEGER", "INT", "INT4", "BIGINT", "INT8":
		return "NUMERIC"
	case "REAL", "FLOAT4", "DOUBLE PRECISION", "FLOAT8":
		return "FLOAT"
	case "BOOL", "BOOLEAN":
		return "BOOLEAN"
	case "UUID", "BYTEA", "JSONB", "INTERVAL":
		return name
	}
	return ""
}

func comparableColumns(a, b reflect.StructField) bool {
	family := comparisonFamily(a)
	return family != "" && family == comparisonFamily(b) && matchingTypes(a.Type, b.Type)
}

func (scope relationScope) comparison(f mink.Filter, bind func(any) string) (string, error) {
	left, field, err := scope.lookup(f.Field, modelField)
	if err != nil {
		return "", err
	}
	if f.Op == mink.FilterOpIsNull || f.Op == mink.FilterOpIsNotNull {
		if f.Value != nil {
			return "", fmt.Errorf("%w: %s takes no value", mink.ErrInvalidQuery, f.Op)
		}
		return left + " " + string(f.Op), nil
	}
	op, ok := filterOpToSQL[f.Op]
	if f.Op == IsDistinctFrom {
		op, ok = "IS DISTINCT FROM", true
	}
	if !ok {
		return "", fmt.Errorf("%w: unsupported comparison %q for %q", mink.ErrInvalidQuery, f.Op, f.Field)
	}
	typ := scalarType(field.Type)
	if f.Op == mink.FilterOpLike && (typ.Kind() != reflect.String || comparisonFamily(field) != "TEXT") {
		return "", fmt.Errorf("%w: LIKE requires a text column for %q", mink.ErrInvalidQuery, f.Field)
	}
	if clock, ok := f.Value.(clockValue); ok {
		right, err := clock.sql(field, bind)
		if err != nil {
			return "", err
		}
		return left + " " + op + " " + right, nil
	}
	if ref, ok := f.Value.(Column); ok {
		right, other, err := scope.lookup(string(ref), modelField)
		if err != nil {
			return "", err
		}
		if !comparableColumns(field, other) {
			return "", fmt.Errorf("%w: incompatible columns %q and %q", mink.ErrInvalidQuery, f.Field, ref)
		}
		return left + " " + op + " " + right, nil
	}
	v := reflect.Indirect(reflect.ValueOf(f.Value))
	if !v.IsValid() || v.Kind() == reflect.Pointer || (v.Kind() == reflect.Slice && v.IsNil()) || !compatibleLiteral(typ, v) {
		return "", fmt.Errorf("%w: invalid value of type %T for %q", mink.ErrInvalidQuery, f.Value, f.Field)
	}
	return left + " " + op + " " + bind(v.Interface()), nil
}

func scalarType(t reflect.Type) reflect.Type {
	if t.Kind() == reflect.Pointer {
		return t.Elem()
	}
	return t
}

func matchingTypes(a, b reflect.Type) bool {
	a, b = scalarType(a), scalarType(b)
	if a == reflect.TypeFor[[]byte]() {
		return a == b
	}
	kind := scalarKindForType(a)
	return kind != scanKindNone && kind == scalarKindForType(b) && a.Kind() == b.Kind()
}

func compatibleLiteral(typ reflect.Type, v reflect.Value) bool {
	switch scalarKindForType(typ) {
	case scanKindInt:
		return v.CanInt() && !typ.OverflowInt(v.Int())
	case scanKindUint:
		return v.CanUint() && !typ.OverflowUint(v.Uint())
	}
	return matchingTypes(typ, v.Type())
}

type projection struct {
	columns []string
	aliases []string
	indexes []int
}

func makeProjection[R any](scope relationScope, fields map[string]string) (projection, error) {
	var p projection
	typ := reflect.TypeFor[R]()
	if typ.Kind() != reflect.Struct {
		return p, fmt.Errorf("%w: projection requires a struct", mink.ErrInvalidQuery)
	}
	for index := range typ.NumField() {
		field := typ.Field(index)
		if !field.IsExported() {
			continue
		}
		ref := fields[field.Name]
		name, src, err := scope.resolve(ref)
		if err != nil {
			return p, fmt.Errorf("projection field %s: %w", field.Name, err)
		}
		if !matchingTypes(src, field.Type) {
			return p, fmt.Errorf("%w: cannot project %q into %s", mink.ErrInvalidQuery, ref, field.Name)
		}
		alias, _, _ := strings.Cut(ref, ".")
		if scope[alias].left != nil && field.Type.Kind() != reflect.Pointer {
			return p, fmt.Errorf("%w: left-joined field %q requires a pointer result", mink.ErrInvalidQuery, ref)
		}
		p.aliases = append(p.aliases, alias)
		p.columns = append(p.columns, name)
		p.indexes = append(p.indexes, index)
	}
	if len(p.columns) == 0 || len(p.columns) != len(fields) {
		return p, fmt.Errorf("%w: provide exactly one source per exported result field", mink.ErrInvalidQuery)
	}
	return p, nil
}

func (p projection) scan(rows *sql.Rows, dst any) error {
	v := reflect.ValueOf(dst).Elem()
	args := make([]any, len(p.indexes))
	for i, index := range p.indexes {
		args[i] = v.Field(index).Addr().Interface()
	}
	return rows.Scan(args...)
}

func selectRows[R any](ctx context.Context, exec dbExecutor, p projection, query string, args []any) ([]R, error) {
	if err := requireExecutor(exec); err != nil {
		return nil, err
	}
	rows, err := exec.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("mink/postgres: query: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var result []R
	for rows.Next() {
		var row R
		if err := p.scan(rows, &row); err != nil {
			return nil, fmt.Errorf("mink/postgres: scan result: %w", err)
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("mink/postgres: read results: %w", err)
	}
	return result, nil
}
