package postgres

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	mink "go-mink.dev"
)

// InsertPlan inserts one or two rows of explicit assignments in one statement.
// Rows must list the same fields in the same order. Omitted columns keep their
// database defaults. Set(field, nil) supplies SQL NULL for nullable fields.
//
// From optionally supplies one source row by its explicitly tagged text or UUID
// primary key. Key and Where filter only that source. Source rows can project
// Column values. A missing or ineligible source inserts nothing.
//
// Conflict specifies a unique key for DO NOTHING, or DO UPDATE if Update is
// present. Guard filters updates only. Use target and excluded in conflict
// expressions. Without Conflict, uniqueness errors propagate normally.
type InsertPlan struct {
	Rows     [][]mink.Assignment
	From     Relation
	Key      string
	Where    Condition
	Conflict []string
	Update   []mink.Assignment
	Guard    Condition
}

type timestampOffset struct {
	column Column
	offset time.Duration
}

// Add projects a timestamptz source column plus an elapsed duration in whole
// microseconds into an InsertPlan row. NULL timestamps remain NULL.
func (c Column) Add(d time.Duration) timestampOffset {
	return timestampOffset{column: c, offset: d}
}

// InsertRows reports the exact number of rows inserted or updated. Skipped
// conflicts and rejected guards contribute zero.
func (r *PostgresRepository[T]) InsertRows(ctx context.Context, plan InsertPlan) (int64, error) {
	return r.insertRows(ctx, r.db, plan)
}

// InsertRows runs the insert in the caller's transaction.
func (tr *TxRepository[T]) InsertRows(ctx context.Context, plan InsertPlan) (int64, error) {
	return tr.repo.insertRows(ctx, tr.tx, plan)
}

func (r *PostgresRepository[T]) insertRows(ctx context.Context, exec dbExecutor, plan InsertPlan) (int64, error) {
	query, args, err := r.buildInsertRows(exec, plan)
	if err != nil {
		return 0, err
	}
	if err := requireExecutor(exec); err != nil {
		return 0, err
	}
	result, err := exec.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("mink/postgres/readmodel: insert rows: %w", err)
	}
	return result.RowsAffected()
}

// InsertOneReturning accepts exactly one proposed row and returns the persisted
// model from the same statement. A skipped write returns (nil, nil).
func (r *PostgresRepository[T]) InsertOneReturning(ctx context.Context, plan InsertPlan) (*T, error) {
	return r.insertOneReturning(ctx, r.db, plan)
}

// InsertOneReturning runs the returning insert in the caller's transaction.
func (tr *TxRepository[T]) InsertOneReturning(ctx context.Context, plan InsertPlan) (*T, error) {
	return tr.repo.insertOneReturning(ctx, tr.tx, plan)
}

func (r *PostgresRepository[T]) insertOneReturning(ctx context.Context, exec dbExecutor, plan InsertPlan) (*T, error) {
	if len(plan.Rows) != 1 {
		return nil, fmt.Errorf("%w: returning insert requires one proposed row", mink.ErrInvalidQuery)
	}
	query, args, err := r.buildInsertRows(exec, plan)
	if err != nil {
		return nil, err
	}
	return r.returning(ctx, exec, query, args)
}

func (r *PostgresRepository[T]) buildInsertRows(exec dbExecutor, p InsertPlan) (string, []any, error) {
	if len(p.Rows) < 1 || len(p.Rows) > 2 {
		return "", nil, fmt.Errorf("%w: expected one or two insert rows", mink.ErrInvalidQuery)
	}
	if len(p.Update) > 0 && len(p.Conflict) == 0 || p.Guard.op != "" && len(p.Update) == 0 {
		return "", nil, fmt.Errorf("%w: a conflict update requires a key and a guard requires an update", mink.ErrInvalidQuery)
	}
	for _, col := range r.columns {
		if reason := isValidIdentifier(col); reason != "" {
			return "", nil, fmt.Errorf("%w: column %q %s", mink.ErrInvalidQuery, col, reason)
		}
	}
	var args parameters
	target := r.As("target")
	target.exec = exec
	b := conditionBuilder{from: target, bind: args.bind, budget: 65535}
	scope := make(relationScope)
	table, where, err := p.source(scope, &b)
	if err != nil {
		return "", nil, err
	}
	var first []mink.Assignment
	var keys, names, rows []string
	for i, row := range p.Rows {
		values, insert, conflict, err := r.insertRow(row, p.Conflict, scope, b.bind, table != "" && len(p.Rows) == 2)
		if err != nil {
			return "", nil, err
		}
		if i == 0 {
			first, keys = insert, conflict
			for _, a := range insert {
				names = append(names, a.Field)
			}
		} else if !slices.EqualFunc(first, insert, func(a, b mink.Assignment) bool { return a.Field == b.Field }) {
			return "", nil, fmt.Errorf("%w: insert rows require identical ordered columns", mink.ErrInvalidQuery)
		}
		rows = append(rows, strings.Join(values, ", "))
	}
	query := "INSERT INTO " + target.table + ` AS "target" (` + quotedColumns(names) + ") "
	switch {
	case table == "":
		query += "VALUES (" + strings.Join(rows, "), (") + ")"
	case len(rows) == 1:
		query += "SELECT " + rows[0] + " FROM " + table + " WHERE " + where
	default:
		// Evaluate eligibility once for both proposals. The lateral VALUES
		// tuple contains exactly the explicit projection, in column order.
		alias := "proposed"
		if p.From.alias == alias {
			alias = "proposals"
		}
		query += "SELECT " + alias + ".* FROM " + table + " CROSS JOIN LATERAL (VALUES (" +
			strings.Join(rows, "), (") + ")) AS " + alias + " WHERE " + where
	}
	if len(keys) > 0 {
		action, err := r.insertConflict(p, first, keys, &b)
		if err != nil {
			return "", nil, err
		}
		query += action
	}
	if len(args) > 65535 {
		return "", nil, fmt.Errorf("%w: too many insert parameters", mink.ErrInvalidQuery)
	}
	return query, args, nil
}

func (p InsertPlan) source(scope relationScope, b *conditionBuilder) (string, string, error) {
	if p.From.model == nil {
		if p.Key != "" || p.Where.op != "" {
			return "", "", fmt.Errorf("%w: insert key and filter require a source", mink.ErrInvalidQuery)
		}
		return "", "", nil
	}
	table, err := scope.add(b.from, p.From)
	if err != nil {
		return "", "", err
	}
	key, err := p.From.declaredKey()
	if err != nil {
		return "", "", err
	}
	column, field, err := scope.lookup(p.From.alias+"."+key, modelField)
	if err != nil {
		return "", "", err
	}
	family := comparisonFamily(field)
	if field.Type.Kind() != reflect.String || (family != "TEXT" && family != "UUID") {
		return "", "", fmt.Errorf("%w: insert source requires a text or UUID key", mink.ErrInvalidQuery)
	}
	where := column + " = " + b.bind(p.Key)
	if p.Where.op != "" {
		filter, err := b.render(scope, p.Where, 0)
		if err != nil {
			return "", "", err
		}
		where += " AND (" + filter + ")"
	}
	return table, where, nil
}

func (r *PostgresRepository[T]) insertConflict(p InsertPlan, first []mink.Assignment, keys []string, b *conditionBuilder) (string, error) {
	prefix := " ON CONFLICT (" + quotedColumns(keys) + ") DO "
	if len(p.Update) == 0 {
		return prefix + "NOTHING", nil
	}
	patch, err := r.prepareConflict(mink.UpsertPatch{Insert: first, Conflict: keys, Update: p.Update})
	if err != nil {
		return "", err
	}
	incoming := r.As("excluded")
	incoming.exec = b.from.exec
	scope := relationScope{"target": b.from, "excluded": incoming}
	set, err := r.conflictAssignments(patch.Update, p.Update, scope, b)
	if err != nil {
		return "", err
	}
	clause := prefix + "UPDATE SET " + strings.Join(set, ", ")
	if p.Guard.op != "" {
		guard, err := b.render(scope, p.Guard, 0)
		if err != nil {
			return "", err
		}
		clause += " WHERE " + guard
	}
	return clause, nil
}
