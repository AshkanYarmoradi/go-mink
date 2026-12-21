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

func (r *PostgresRepository[T]) updateIfWithExecutor(ctx context.Context, exec dbExecutor, id string, guards []mink.Filter, changes []mink.Assignment) (bool, error) {
	if len(r.columns) == 0 {
		return false, fmt.Errorf("%w: UpdateIf requires a key column", mink.ErrInvalidQuery)
	}
	// PostgreSQL truncates long identifiers, which could alias another field.
	for _, column := range r.columns {
		if len(column) > 63 {
			return false, fmt.Errorf("%w: column %q exceeds 63 bytes", mink.ErrInvalidQuery, column)
		}
	}
	key := r.columns[r.idIndex]
	where, set, err := mink.PrepareConditionalUpdate[T](key, guards, changes)
	if err != nil {
		return false, err
	}

	args := make([]any, 0, len(set)+1+len(where))
	bind := func(value any) string {
		args = append(args, value)
		return fmt.Sprintf("$%d", len(args))
	}
	assignments := make([]string, len(set))
	for i, a := range set {
		col := quoteIdentifier(a.Field)
		value := bind(a.Value)
		if a.IfNull {
			value = "COALESCE(" + col + ", " + value + ")"
		}
		assignments[i] = col + " = " + value
	}
	predicates := []string{quoteIdentifier(key) + " = " + bind(id)}
	for _, g := range where {
		col := quoteIdentifier(g.Field)
		if g.Op == mink.FilterOpIsNull {
			predicates = append(predicates, col+" IS NULL")
		} else {
			predicates = append(predicates, col+" = "+bind(g.Value))
		}
	}

	query := fmt.Sprintf("UPDATE %s SET %s WHERE %s",
		quoteQualifiedTable(r.config.schema, r.config.tableName),
		strings.Join(assignments, ", "), strings.Join(predicates, " AND "))
	result, err := exec.ExecContext(ctx, query, args...)
	if err != nil {
		return false, fmt.Errorf("mink/postgres/readmodel: conditional update failed: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("mink/postgres/readmodel: conditional update count: %w", err)
	}
	if n > 1 {
		return false, fmt.Errorf("mink/postgres/readmodel: conditional update affected %d rows, expected a unique key", n)
	}
	return n == 1, nil
}
