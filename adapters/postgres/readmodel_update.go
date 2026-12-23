package postgres

import (
	"context"
	"fmt"
	"strings"

	mink "go-mink.dev"
)

var (
	_ mink.ConditionalUpdater = (*PostgresRepository[any])(nil)
	_ mink.ConditionalUpdater = (*TxRepository[any])(nil)
	_ mink.GuardedUpdater     = (*PostgresRepository[any])(nil)
	_ mink.GuardedUpdater     = (*TxRepository[any])(nil)
	_ mink.BulkUpdater        = (*PostgresRepository[any])(nil)
	_ mink.BulkUpdater        = (*TxRepository[any])(nil)
)

// UpdateIf applies a guarded patch to one existing row in a single UPDATE.
// The configured key must be unique, including on externally managed tables.
// A missing row, failed guard, or suppressing BEFORE trigger returns false, nil.
func (r *PostgresRepository[T]) UpdateIf(ctx context.Context, id string, guards []mink.Filter, changes ...mink.Assignment) (bool, error) {
	return r.updateIfWithExecutor(ctx, r.db, id, guards, changes)
}

// UpdateIf executes the guarded update in the caller's transaction.
// The caller owns commit, rollback and transaction retries.
func (tr *TxRepository[T]) UpdateIf(ctx context.Context, id string, guards []mink.Filter, changes ...mink.Assignment) (bool, error) {
	return tr.repo.updateIfWithExecutor(ctx, tr.tx, id, guards, changes)
}

func (r *PostgresRepository[T]) mutationKey() (string, error) {
	if len(r.columns) == 0 {
		return "", fmt.Errorf("%w: a read-model write requires a key column", mink.ErrInvalidQuery)
	}
	// PostgreSQL truncates long identifiers, which could alias another field.
	for i, column := range r.columns {
		if i != r.idIndex && r.tableSchema.Columns[i].PrimaryKey {
			return "", fmt.Errorf("%w: a read-model write requires a single key", mink.ErrInvalidQuery)
		}
		if len(column) > 63 {
			return "", fmt.Errorf("%w: column %q exceeds 63 bytes", mink.ErrInvalidQuery, column)
		}
	}
	return r.columns[r.idIndex], nil
}

func (r *PostgresRepository[T]) updateIfWithExecutor(ctx context.Context, exec dbExecutor, id string, guards []mink.Filter, changes []mink.Assignment) (bool, error) {
	guard, err := mink.UpdateIfPredicate(guards)
	if err != nil {
		return false, err
	}
	return r.updateWhere(ctx, exec, id, guard, changes)
}

// UpdateWhere applies a grouped predicate to one row identified by its key.
func (r *PostgresRepository[T]) UpdateWhere(ctx context.Context, id string, guard mink.Predicate, changes ...mink.Assignment) (bool, error) {
	return r.updateWhere(ctx, r.db, id, guard, changes)
}

// UpdateWhere applies a guarded patch inside the caller's transaction.
func (tr *TxRepository[T]) UpdateWhere(ctx context.Context, id string, guard mink.Predicate, changes ...mink.Assignment) (bool, error) {
	return tr.repo.updateWhere(ctx, tr.tx, id, guard, changes)
}

func (r *PostgresRepository[T]) updateWhere(ctx context.Context, exec dbExecutor, id string, guard mink.Predicate, changes []mink.Assignment) (bool, error) {
	n, err := r.updateMatching(ctx, exec, &id, guard, changes)
	if err != nil {
		return false, err
	}
	if n > 1 {
		return false, fmt.Errorf("mink/postgres/readmodel: conditional update affected %d rows, expected a unique key", n)
	}
	return n == 1, nil
}

// UpdateMany atomically patches all matching rows and returns the affected count.
func (r *PostgresRepository[T]) UpdateMany(ctx context.Context, guard mink.Predicate, changes ...mink.Assignment) (int64, error) {
	return r.updateMatching(ctx, r.db, nil, guard, changes)
}

// UpdateMany executes a single bulk update in the caller's transaction.
func (tr *TxRepository[T]) UpdateMany(ctx context.Context, guard mink.Predicate, changes ...mink.Assignment) (int64, error) {
	return tr.repo.updateMatching(ctx, tr.tx, nil, guard, changes)
}

// ValidateUpdate checks a predicate and its assignments without executing SQL.
func (r *PostgresRepository[T]) ValidateUpdate(guard mink.Predicate, changes ...mink.Assignment) error {
	key, err := r.mutationKey()
	if err != nil {
		return err
	}
	_, set, err := mink.PreparePredicateUpdate[T](key, guard, changes)
	if err != nil {
		return err
	}
	return r.validateComputed(set)
}

// ValidateUpdate checks a proposed update without using the transaction.
func (tr *TxRepository[T]) ValidateUpdate(guard mink.Predicate, changes ...mink.Assignment) error {
	return tr.repo.ValidateUpdate(guard, changes...)
}

func (r *PostgresRepository[T]) buildUpdate(id *string, guard mink.Predicate, changes []mink.Assignment) (string, []any, error) {
	key, err := r.mutationKey()
	if err != nil {
		return "", nil, err
	}
	where, set, err := mink.PreparePredicateUpdate[T](key, guard, changes)
	if err != nil {
		return "", nil, err
	}
	if err := r.validateComputed(set); err != nil {
		return "", nil, err
	}
	args := make(parameters, 0, len(set)+2)
	bind := args.bind
	assignments := renderAssignments(set, "", bind)
	var condition string
	if id != nil {
		condition = quoteIdentifier(key) + " = " + bind(*id) + " AND "
	}
	condition += predicateSQL(where, bind)

	query := fmt.Sprintf("UPDATE %s SET %s WHERE %s",
		quoteQualifiedTable(r.config.schema, r.config.tableName),
		strings.Join(assignments, ", "), condition)
	return query, args, nil
}

func renderAssignments(set []mink.Assignment, qualifier string, bind func(any) string) []string {
	assignments := make([]string, len(set))
	for i, a := range set {
		assignments[i] = renderAssignment(a, qualifier, bind)
	}
	return assignments
}

func renderAssignment(a mink.Assignment, qualifier string, bind func(any) string) string {
	stored := qualifiedColumn(qualifier, a.Field)
	var value string
	switch v := a.Value.(type) {
	case mink.IntegerExpression:
		if v.Maximum {
			value = "GREATEST(" + stored + ", " + bind(v.Operand) + ")"
		} else {
			value = stored + " + " + bind(v.Operand)
		}
	default:
		value = bind(v)
		if a.IfNull {
			value = "COALESCE(" + stored + ", " + value + ")"
		}
	}
	return quoteIdentifier(a.Field) + " = " + value
}

func qualifiedColumn(qualifier, name string) string {
	if qualifier == "" {
		return quoteIdentifier(name)
	}
	return quoteIdentifier(qualifier) + "." + quoteIdentifier(name)
}

func (r *PostgresRepository[T]) updateMatching(ctx context.Context, exec dbExecutor, id *string, guard mink.Predicate, changes []mink.Assignment) (int64, error) {
	query, args, err := r.buildUpdate(id, guard, changes)
	if err != nil {
		return 0, err
	}
	if err := requireExecutor(exec); err != nil {
		return 0, err
	}
	result, err := exec.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("mink/postgres/readmodel: conditional update failed: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("mink/postgres/readmodel: conditional update count: %w", err)
	}
	return n, nil
}

// predicateSQL receives only validated, canonical predicates. Parenthesizing
// each disjunction keeps every branch subject to the outer ID condition.
func predicateSQL(p mink.Predicate, bind func(any) string) string {
	return qualifiedPredicateSQL(p, "", bind)
}

func qualifiedPredicateSQL(p mink.Predicate, qualifier string, bind func(any) string) string {
	if f := p.Filter; f != nil {
		column := qualifiedColumn(qualifier, f.Field)
		switch f.Op {
		case mink.FilterOpIsNull:
			return column + " IS NULL"
		case mink.FilterOpIsNotNull:
			return column + " IS NOT NULL"
		default:
			return column + " " + filterOpToSQL[f.Op] + " " + bind(f.Value)
		}
	}
	children := p.And
	if p.Or != nil {
		children = p.Or
	}
	parts := make([]string, len(children))
	for i, child := range children {
		parts[i] = qualifiedPredicateSQL(child, qualifier, bind)
	}
	if p.Or != nil {
		return "(" + strings.Join(parts, " OR ") + ")"
	}
	return strings.Join(parts, " AND ")
}
