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

// RowClaim selects a bounded queue batch for a patch with an optional lease.
// Tag every immutable key field pk. OrderBy must end in those queue fields in
// declaration order, except components fixed by a literal equality in Where.
// Coalesce maps a qualified timestamp order field to a qualified fallback
// timestamp on the same queue. Fields must project every key and lease token.
//
// A lease uses PostgreSQL transaction time for availability and expiration.
// Set both Lease fields and a positive Duration in whole microseconds, or
// omit all three and supply a patch that moves the row out of eligibility.
type RowClaim struct {
	SelectQuery
	Coalesce map[string]string
	Lease    mink.LeaseFields
	Duration time.Duration
}

// ClaimRows locks eligible queue rows with SKIP LOCKED, applies changes and
// returns persisted values in selection order, all in one statement. Related
// fields come from the selection snapshot. An empty selection is not an error.
// WithTx on From leaves commit, rollback on any error and retries to the caller.
func ClaimRows[R any](ctx context.Context, q RowClaim, changes ...mink.Assignment) ([]R, error) {
	p, query, args, err := buildRowClaim[R](q, changes)
	if err != nil {
		return nil, err
	}
	return runClaim[R](ctx, q.From, p, query, args)
}

func buildRowClaim[R any](q RowClaim, changes []mink.Assignment) (projection, string, []any, error) {
	if q.Distinct || q.Limit <= 0 || q.Where.op == "" || q.From.queuePatch == nil {
		return projection{}, "", nil, fmt.Errorf("%w: claim requires a queue, eligibility, positive limit and individual rows", mink.ErrInvalidQuery)
	}
	for _, join := range q.Joins {
		if _, err := join.Table.declaredKey(); err != nil {
			return projection{}, "", nil, err
		}
	}
	var args parameters
	scope, source, where, err := compileRelations(q.From, q.Joins, q.Where, args.bind)
	if err != nil {
		return projection{}, "", nil, err
	}
	patch, err := q.From.queuePatch(q.Lease, changes)
	if err != nil {
		return projection{}, "", nil, err
	}
	order, err := q.claimOrder(scope, patch.keys)
	if err != nil {
		return projection{}, "", nil, err
	}
	p, err := makeProjection[R](scope, q.Fields)
	if err != nil {
		return projection{}, "", nil, err
	}
	s := claimSelection{source: source, alias: quoteIdentifier(q.From.alias), eligible: where}
	if err := patch.apply(&s, p, q, args.bind); err != nil {
		return projection{}, "", nil, err
	}
	return p, s.statement(q.From.table, patch.keys, order, args.bind(q.Limit)), args, nil
}

func (patch queuePatch) apply(s *claimSelection, p projection, q RowClaim, bind func(any) string) error {
	required := patch.keys
	set, err := patch.render(q.From.model, "q", bind)
	if err != nil {
		return err
	}
	if patch.lease.Token != "" {
		if q.Duration <= 0 || q.Duration%time.Microsecond != 0 {
			return fmt.Errorf("%w: a lease requires positive whole microseconds", mink.ErrInvalidQuery)
		}
		until := patch.lease.Until
		_, i, err := modelField(q.From.model, until)
		if err != nil {
			return err
		}
		deadline, err := TransactionTime().Add(q.Duration).sql(q.From.model.Field(i), bind)
		if err != nil {
			return err
		}
		s.available(until, "CURRENT_TIMESTAMP")
		set = append(set, quoteIdentifier(patch.lease.Token)+" = gen_random_uuid()", quoteIdentifier(until)+" = "+deadline)
		required = append(slices.Clone(required), patch.lease.Token)
	} else if q.Duration != 0 {
		return fmt.Errorf("%w: a duration requires a lease", mink.ErrInvalidQuery)
	}
	s.assignment = strings.Join(set, ", ")
	return s.returnFields(p, q.From.alias, required)
}

// Only direct literal equalities under AND fix a queue key. In particular,
// equality to a joined column, an OR arm or an EXISTS witness proves nothing.
// compileRelations has already validated and bounded this condition tree.
func fixedClaimKey(where Condition, scope relationScope, key string) bool {
	if where.op == "AND" {
		for _, child := range where.children {
			if fixedClaimKey(child, scope, key) {
				return true
			}
		}
	}
	if where.op != "WHERE" || where.filter.Op != mink.FilterOpEq {
		return false
	}
	_, literal := where.filter.Value.(string)
	column, _, err := scope.resolve(where.filter.Field)
	return literal && err == nil && column == key
}

func (q RowClaim) claimOrder(scope relationScope, keys []string) ([]claimOrder, error) {
	if len(q.OrderBy) == 0 || len(q.OrderBy) > q.From.model.NumField() {
		return nil, fmt.Errorf("%w: invalid claim order", mink.ErrInvalidQuery)
	}
	order := make([]claimOrder, len(q.OrderBy))
	seen := make(map[string]bool)
	used := 0
	for i, o := range q.OrderBy {
		column, field, err := q.orderField(scope, o.Field)
		if err != nil {
			return nil, err
		}
		if seen[column] {
			return nil, fmt.Errorf("%w: duplicate order field %q", mink.ErrInvalidQuery, o.Field)
		}
		seen[column] = true
		if fallback, ok := q.Coalesce[o.Field]; ok {
			other, alt, err := q.orderField(scope, fallback)
			if err != nil {
				return nil, err
			}
			if other == column || scalarType(field.Type) != reflect.TypeFor[time.Time]() || !comparableColumns(field, alt) {
				return nil, fmt.Errorf("%w: COALESCE requires two compatible timestamps", mink.ErrInvalidQuery)
			}
			column = "COALESCE(" + column + ", " + other + ")"
			used++
		}
		order[i] = claimOrder{column, o.Desc}
	}
	if used != len(q.Coalesce) {
		return nil, fmt.Errorf("%w: unused claim ordering fallback", mink.ErrInvalidQuery)
	}
	end := len(order)
	for _, key := range slices.Backward(keys) {
		column := qualifiedColumn(q.From.alias, key)
		if end > 0 && order[end-1].expr == column {
			end--
		} else if !fixedClaimKey(q.Where, scope, column) {
			return nil, fmt.Errorf("%w: claim ordering must end in the complete key", mink.ErrInvalidQuery)
		}
	}
	return order, nil
}

func (q RowClaim) orderField(scope relationScope, name string) (string, reflect.StructField, error) {
	if !strings.HasPrefix(name, q.From.alias+".") {
		return "", reflect.StructField{}, fmt.Errorf("%w: claim order requires queue fields", mink.ErrInvalidQuery)
	}
	expr, field, err := scope.lookup(name, modelField)
	if err == nil && comparisonFamily(field) == "" {
		err = fmt.Errorf("%w: unsupported order field %q", mink.ErrInvalidQuery, name)
	}
	return expr, field, err
}
