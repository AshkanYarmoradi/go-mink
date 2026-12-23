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

// ClaimQuery adds a lease to a typed selection. From is the queue, Where is
// required and OrderBy must use queue fields ending in its unique key. Fields
// must return the queue key and lease token. To record an observed version,
// supply a qualified VersionFrom and an unqualified queue field VersionInto.
// Rows without an observed version cannot be claimed when this pair is set.
// Distinct is unsupported because a claim locks individual queue rows.
type ClaimQuery struct {
	SelectQuery
	Lease       mink.LeaseFields
	Now         time.Time
	Duration    time.Duration
	VersionFrom string
	VersionInto string
}

// ClaimJoined locks only qualifying queue rows, skipping locked rows, and
// leases them in one statement. Queue fields come from the persisted update,
// related fields from the candidate snapshot. WithTx on From leaves commit
// and rollback to the caller. Recheck mutable eligibility before dispatch.
func ClaimJoined[R any](ctx context.Context, q ClaimQuery) ([]R, error) {
	p, query, args, err := buildJoinedClaim[R](q)
	if err != nil {
		return nil, err
	}
	return withMutationTx(ctx, q.From.exec, func(tx dbExecutor) ([]R, error) {
		return selectRows[R](ctx, tx, p, query, args)
	})
}

func (q ClaimQuery) plan() (claimPlan, error) {
	if q.Distinct {
		return claimPlan{}, fmt.Errorf("%w: a row claim cannot use DISTINCT", mink.ErrInvalidQuery)
	}
	if q.From.prepareClaim == nil || q.Where.op == "" {
		return claimPlan{}, fmt.Errorf("%w: a claim needs a queue and eligibility condition", mink.ErrInvalidQuery)
	}
	order := slices.Clone(q.OrderBy)
	for i, o := range order {
		alias, name, ok := strings.Cut(o.Field, ".")
		if !ok || alias != q.From.alias {
			return claimPlan{}, fmt.Errorf("%w: claim order must use queue fields", mink.ErrInvalidQuery)
		}
		order[i].Field = name
	}
	return q.From.prepareClaim(mink.ClaimOptions{
		OrderBy: order, Limit: q.Limit, Now: q.Now, Duration: q.Duration, Lease: q.Lease,
	})
}

func buildJoinedClaim[R any](q ClaimQuery) (projection, string, []any, error) {
	plan, err := q.plan()
	if err != nil {
		return projection{}, "", nil, err
	}
	var args parameters
	scope, source, where, err := compileRelations(q.From, q.Joins, q.Where, args.bind)
	if err != nil {
		return projection{}, "", nil, err
	}
	proj, err := makeProjection[R](scope, q.Fields)
	if err != nil {
		return projection{}, "", nil, err
	}
	selection := claimSelection{source: source, alias: quoteIdentifier(q.From.alias), eligible: where}
	for i, expr := range proj.columns {
		if proj.aliases[i] == q.From.alias {
			// The UPDATE uses its own fixed alias, independent of the SELECT.
			expr = "q" + strings.TrimPrefix(expr, selection.alias)
		} else {
			expr = selection.capture(expr)
		}
		selection.projection = append(selection.projection, expr)
	}
	for _, col := range []string{plan.key, plan.lease.Token} {
		if !slices.Contains(selection.projection, "q."+quoteIdentifier(col)) {
			return projection{}, "", nil, fmt.Errorf("%w: claim must return queue field %q", mink.ErrInvalidQuery, col)
		}
	}
	if q.VersionFrom != "" || q.VersionInto != "" {
		if err := q.captureVersion(&selection, scope, plan); err != nil {
			return projection{}, "", nil, err
		}
	}
	statement := plan.statement(selection, args.bind)
	if len(args) > 65535 {
		return projection{}, "", nil, fmt.Errorf("%w: too many claim parameters", mink.ErrInvalidQuery)
	}
	return proj, statement, args, nil
}

func (q ClaimQuery) captureVersion(s *claimSelection, scope relationScope, plan claimPlan) error {
	source, typ, err := scope.resolveField(q.VersionFrom, integerColumn)
	if err != nil {
		return err
	}
	column, index, err := integerColumn(q.From.model, q.VersionInto)
	if err != nil {
		return err
	}
	dst := q.From.model.Field(index).Type
	if column == plan.key || !matchingTypes(typ, dst) || typ.Kind() == reflect.Pointer {
		return fmt.Errorf("%w: expected compatible signed version fields and a non-NULL source", mink.ErrInvalidQuery)
	}
	// Externally managed tables may allow NULL even for a scalar Go field.
	s.eligible = "(" + s.eligible + ") AND " + source + " IS NOT NULL"
	s.assignment = ", " + quoteIdentifier(column) + " = " + s.capture(source)
	return nil
}

// capture carries a value from the locked candidate into UPDATE ... RETURNING.
// Generated aliases are disjoint from the sort aliases and model field names.
func (s *claimSelection) capture(expr string) string {
	name := fmt.Sprintf("v%d", len(s.extra))
	s.extra = append(s.extra, expr+" AS "+name)
	return "ready." + name
}
