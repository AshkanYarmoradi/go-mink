package postgres

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"

	mink "go-mink.dev"
)

// SumUpsert writes one integer total from Source to Target. Sum is a
// qualified source field and Where is required. Target is a destination
// field, omitted from Insert. Minimum, if set, floors the total after NULL
// sums become zero. Insert supplies literal values including the conflict key.
type SumUpsert struct {
	Source   Relation
	Where    Condition
	Sum      string
	Target   string
	Minimum  *int64
	Conflict []string
	Insert   []mink.Assignment
}

// UpsertSum computes a filtered sum and writes it in one INSERT ... SELECT.
// On conflict it replaces the total and supplied non-key fields, preserving
// all other fields. It returns the persisted row or nil for a suppressed write.
func (r *PostgresRepository[T]) UpsertSum(ctx context.Context, q SumUpsert) (*T, error) {
	return r.upsertSum(ctx, r.db, q)
}

// UpsertSum reads and writes in the caller's transaction. The caller owns
// commit, rollback and transaction retries.
func (tr *TxRepository[T]) UpsertSum(ctx context.Context, q SumUpsert) (*T, error) {
	return tr.repo.upsertSum(ctx, tr.tx, q)
}

func (r *PostgresRepository[T]) upsertSum(ctx context.Context, exec dbExecutor, q SumUpsert) (*T, error) {
	if q.Source.db != r.db || (q.Source.exec != q.Source.db && q.Source.exec != exec) {
		return nil, fmt.Errorf("%w: sum source uses a different database or transaction", mink.ErrInvalidQuery)
	}
	q.Source.exec = exec
	var args parameters
	scope, from, where, err := compileRelations(q.Source, nil, q.Where, args.bind)
	if err != nil {
		return nil, err
	}
	if where == "" {
		return nil, fmt.Errorf("%w: sum requires a source condition", mink.ErrInvalidQuery)
	}
	column, typ, err := scope.resolve(q.Sum)
	if err != nil {
		return nil, err
	}
	switch scalarType(typ).Kind() {
	case reflect.Int16, reflect.Int32, reflect.Int, reflect.Int64:
	default:
		return nil, fmt.Errorf("%w: sum requires a signed integer source", mink.ErrInvalidQuery)
	}
	total := "COALESCE(SUM(" + column + "), 0)"
	var floor int64
	if q.Minimum != nil {
		floor = *q.Minimum
		total = "GREATEST(" + total + ", " + args.bind(floor) + ")"
	}

	// Validate the computed slot like a literal insert and a signed integer
	// update. Only the aggregate expression is emitted for this slot.
	patch, err := r.validateUpsert(mink.UpsertPatch{
		Conflict: q.Conflict,
		Insert:   append(slices.Clone(q.Insert), mink.Set(q.Target, int64(0))),
		Update:   []mink.Assignment{mink.Maximum(q.Target, floor)},
	})
	if err != nil {
		return nil, err
	}
	columns, values := insertValues(patch.Insert[:len(q.Insert)], args.bind)
	if len(args) > 65535 {
		return nil, fmt.Errorf("%w: too many sum upsert parameters", mink.ErrInvalidQuery)
	}
	columns = append(columns, patch.Update[0].Field)
	values = append(values, total)

	var set []string
	for _, col := range r.tableSchema.Columns {
		if col.PrimaryKey || slices.Contains(patch.Conflict, col.Name) || !slices.Contains(columns, col.Name) {
			continue
		}
		name := quoteIdentifier(col.Name)
		set = append(set, name+" = EXCLUDED."+name)
	}
	query := fmt.Sprintf(`INSERT INTO %s AS "target" (%s)
        SELECT %s FROM %s WHERE %s
        ON CONFLICT (%s) DO UPDATE SET %s`,
		quoteQualifiedTable(r.config.schema, r.config.tableName), quotedColumns(columns),
		strings.Join(values, ", "), from, where, quotedColumns(patch.Conflict), strings.Join(set, ", "))
	return r.returning(ctx, exec, query, args)
}
