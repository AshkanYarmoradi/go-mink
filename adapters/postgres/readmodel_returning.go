package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	mink "go-mink.dev"
)

var (
	_ mink.ReturningUpdater[any]  = (*PostgresRepository[any])(nil)
	_ mink.ReturningUpdater[any]  = (*TxRepository[any])(nil)
	_ mink.ReturningUpserter[any] = (*PostgresRepository[any])(nil)
	_ mink.ReturningUpserter[any] = (*TxRepository[any])(nil)
)

type parameters []any

func (args *parameters) bind(value any) string {
	*args = append(*args, value)
	return fmt.Sprintf("$%d", len(*args))
}

func quotedColumns(columns []string) string {
	names := make([]string, len(columns))
	for i, col := range columns {
		names[i] = quoteIdentifier(col)
	}
	return strings.Join(names, ", ")
}

// UpdateReturning applies a guarded patch and returns the persisted row from
// the same UPDATE. A missing row or rejected guard returns (nil, nil).
func (r *PostgresRepository[T]) UpdateReturning(ctx context.Context, id string, guard mink.Predicate, changes ...mink.Assignment) (*T, error) {
	return r.updateReturning(ctx, r.db, id, guard, changes)
}

// UpdateReturning runs the guarded update in the caller's transaction.
func (tr *TxRepository[T]) UpdateReturning(ctx context.Context, id string, guard mink.Predicate, changes ...mink.Assignment) (*T, error) {
	return tr.repo.updateReturning(ctx, tr.tx, id, guard, changes)
}

func (r *PostgresRepository[T]) updateReturning(ctx context.Context, exec dbExecutor, id string, guard mink.Predicate, changes []mink.Assignment) (*T, error) {
	query, args, err := r.buildUpdate(&id, guard, changes)
	if err != nil {
		return nil, err
	}
	return r.returning(ctx, exec, query, args)
}

// UpsertReturning inserts only supplied fields or patches the row matching
// the explicit conflict key. A rejected conflict guard returns (nil, nil).
// Update may use Column, Case or IncrementIf with "target" (the original
// row) and "excluded" (the proposed row, including defaults).
func (r *PostgresRepository[T]) UpsertReturning(ctx context.Context, patch mink.UpsertPatch) (*T, error) {
	return r.upsertReturning(ctx, r.db, patch, Condition{})
}

// UpsertReturning runs the upsert in the caller's transaction.
func (tr *TxRepository[T]) UpsertReturning(ctx context.Context, patch mink.UpsertPatch) (*T, error) {
	return tr.repo.upsertReturning(ctx, tr.tx, patch, Condition{})
}

func (r *PostgresRepository[T]) validateUpsert(patch mink.UpsertPatch) (mink.UpsertPatch, error) {
	p, err := mink.PrepareUpsert[T](patch)
	if err != nil {
		return mink.UpsertPatch{}, err
	}
	for _, col := range r.tableSchema.Columns {
		if reason := isValidIdentifier(col.Name); reason != "" {
			return mink.UpsertPatch{}, fmt.Errorf("%w: column %q %s", mink.ErrInvalidQuery, col.Name, reason)
		}
		if col.PrimaryKey {
			for _, a := range p.Update {
				if a.Field == col.Name {
					return mink.UpsertPatch{}, fmt.Errorf("%w: cannot update key %q", mink.ErrInvalidQuery, a.Field)
				}
			}
		}
	}
	return p, r.validateComputed(p.Update)
}

func (r *PostgresRepository[T]) upsertReturning(ctx context.Context, exec dbExecutor, patch mink.UpsertPatch, where Condition) (*T, error) {
	p, err := r.prepareConflict(patch)
	if err != nil {
		return nil, err
	}
	var args parameters
	columns, values := insertValues(p.Insert, args.bind)
	target, incoming := r.As("target"), r.As("excluded")
	target.exec, incoming.exec = exec, exec
	scope := relationScope{"target": target, "excluded": incoming}
	builder := conditionBuilder{from: target, bind: args.bind, budget: 65535 - len(values)}
	set, err := r.conflictAssignments(p.Update, patch.Update, scope, &builder)
	if err != nil {
		return nil, err
	}
	query := fmt.Sprintf(`INSERT INTO %s AS "target" (%s) VALUES (%s) ON CONFLICT (%s) DO UPDATE SET %s`,
		quoteQualifiedTable(r.config.schema, r.config.tableName), quotedColumns(columns),
		strings.Join(values, ", "), quotedColumns(p.Conflict), strings.Join(set, ", "))
	if p.Guard != nil {
		query += " WHERE " + qualifiedPredicateSQL(*p.Guard, "target", args.bind)
	}
	if where.op != "" {
		guard, err := builder.render(scope, where, 0)
		if err != nil {
			return nil, err
		}
		query += " WHERE " + guard
	}
	if len(args) > 65535 {
		return nil, fmt.Errorf("%w: too many upsert parameters", mink.ErrInvalidQuery)
	}
	return r.returning(ctx, exec, query, args)
}

func insertValues(insert []mink.Assignment, bind func(any) string) ([]string, []string) {
	columns := make([]string, len(insert))
	values := make([]string, len(insert))
	for i, a := range insert {
		columns[i], values[i] = a.Field, bind(a.Value)
	}
	return columns, values
}

func (r *PostgresRepository[T]) returning(ctx context.Context, exec dbExecutor, query string, args []any) (*T, error) {
	return withMutationTx(ctx, exec, func(tx dbExecutor) (*T, error) {
		return r.scanMutation(tx.QueryRowContext(ctx, query+" RETURNING "+quotedColumns(r.columns), args...))
	})
}

func (r *PostgresRepository[T]) scanMutation(row *sql.Row) (*T, error) {
	model := new(T)
	sc := r.getScanTargets(model)
	if err := row.Scan(sc.ptrs...); errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("mink/postgres/readmodel: returning mutation: %w", r.mapScanError(err))
	}
	if err := sc.run(); err != nil {
		return nil, err
	}
	return model, nil
}

// Keep a scan or decode error from committing a standalone mutation. A
// caller-supplied transaction always remains under the caller's control.
func withMutationTx[R any](ctx context.Context, exec dbExecutor, run func(dbExecutor) (R, error)) (R, error) {
	var zero R
	if err := requireExecutor(exec); err != nil {
		return zero, err
	}
	db, own := exec.(*sql.DB)
	if !own {
		return run(exec)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return zero, fmt.Errorf("mink/postgres: begin mutation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	result, err := run(tx)
	if err != nil {
		return zero, err
	}
	if err := tx.Commit(); err != nil {
		return zero, fmt.Errorf("mink/postgres: commit mutation: %w", err)
	}
	return result, nil
}

func requireExecutor(exec dbExecutor) error {
	if exec == nil || exec == (*sql.DB)(nil) || exec == (*sql.Tx)(nil) {
		return fmt.Errorf("%w: a database or transaction is required", mink.ErrInvalidQuery)
	}
	return nil
}
