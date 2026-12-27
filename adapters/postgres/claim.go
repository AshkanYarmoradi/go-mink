package postgres

import (
	"context"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"time"

	mink "go-mink.dev"
)

var (
	_ mink.ClaimQueue[any] = (*PostgresRepository[any])(nil)
	_ mink.ClaimQueue[any] = (*TxRepository[any])(nil)
)

// Claim locks available rows, leases them and returns their persisted values
// in one statement. It commits only after every returned row has been scanned.
func (r *PostgresRepository[T]) Claim(ctx context.Context, opts mink.ClaimOptions) ([]*T, error) {
	return r.claim(ctx, r.db, opts)
}

// Claim leases rows in the caller's transaction. Commit before dispatching
// any work and roll back on error.
func (tr *TxRepository[T]) Claim(ctx context.Context, opts mink.ClaimOptions) ([]*T, error) {
	return tr.repo.claim(ctx, tr.tx, opts)
}

func (r *PostgresRepository[T]) claim(ctx context.Context, exec dbExecutor, opts mink.ClaimOptions) ([]*T, error) {
	query, args, err := r.claimSQL(opts)
	if err != nil {
		return nil, err
	}
	return withMutationTx(ctx, exec, func(tx dbExecutor) ([]*T, error) {
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("mink/postgres: claim: %w", err)
		}
		defer func() { _ = rows.Close() }()
		return r.scanRows(rows)
	})
}

func leaseDeadline(now time.Time, duration time.Duration) (time.Time, error) {
	if now.IsZero() || duration <= 0 || duration%time.Microsecond != 0 {
		return time.Time{}, fmt.Errorf("%w: lease requires a clock reading and positive whole microseconds", mink.ErrInvalidQuery)
	}
	return now.UTC().Truncate(time.Microsecond).Add(duration), nil
}

// A lower timestamp precision can round a valid deadline back to Now.
var leaseDeadlineType = regexp.MustCompile(`(?i)^(?:timestamptz(?:\s*\(\s*6\s*\))?|timestamp(?:\s*\(\s*6\s*\))?\s+with\s+time\s+zone)$`)

func (r *PostgresRepository[T]) leaseFields(fields mink.LeaseFields) (mink.LeaseFields, error) {
	token, t, err := r.modelField(fields.Token)
	if err != nil {
		return mink.LeaseFields{}, err
	}
	until, u, err := r.modelField(fields.Until)
	if err != nil {
		return mink.LeaseFields{}, err
	}
	if r.modelType.Field(t).Type != reflect.TypeFor[*string]() || r.modelType.Field(u).Type != reflect.TypeFor[*time.Time]() {
		return mink.LeaseFields{}, fmt.Errorf("%w: expected *string token and *time.Time deadline", mink.ErrInvalidQuery)
	}
	mapping, _ := parseFieldTag(r.modelType.Field(u))
	if !leaseDeadlineType.MatchString(strings.TrimSpace(mapping.SQLType)) {
		return mink.LeaseFields{}, fmt.Errorf("%w: lease deadline %q requires microsecond precision timestamptz", mink.ErrInvalidQuery, until)
	}
	for _, column := range r.tableSchema.Columns {
		if column.PrimaryKey && (token == column.Name || until == column.Name) {
			return mink.LeaseFields{}, fmt.Errorf("%w: a lease field cannot be a repository key", mink.ErrInvalidQuery)
		}
	}
	return mink.LeaseFields{Token: token, Until: until}, nil
}

type claimPlan struct {
	table, key string
	lease      mink.LeaseFields
	now, until time.Time
	order      []mink.OrderBy
	limit      int
}

func (r *PostgresRepository[T]) prepareClaim(opts mink.ClaimOptions) (claimPlan, error) {
	key, err := r.singleKey()
	if err != nil {
		return claimPlan{}, err
	}
	_, keyIndex, err := r.modelField(key)
	if err != nil {
		return claimPlan{}, err
	}
	if r.modelType.Field(keyIndex).Type.Kind() != reflect.String {
		return claimPlan{}, fmt.Errorf("%w: claim requires a string key", mink.ErrInvalidQuery)
	}
	lease, err := r.leaseFields(opts.Lease)
	if err != nil {
		return claimPlan{}, err
	}
	if key == lease.Token || key == lease.Until {
		return claimPlan{}, fmt.Errorf("%w: cannot use a key as a lease field", mink.ErrInvalidQuery)
	}
	until, err := leaseDeadline(opts.Now, opts.Duration)
	if err != nil {
		return claimPlan{}, err
	}
	if opts.Limit <= 0 || len(opts.OrderBy) == 0 || len(opts.OrderBy) > len(r.columns) {
		return claimPlan{}, fmt.Errorf("%w: claim requires a positive limit and deterministic order", mink.ErrInvalidQuery)
	}
	seen := make(map[string]bool)
	order := make([]mink.OrderBy, len(opts.OrderBy))
	for i, sort := range opts.OrderBy {
		column, _, err := r.modelField(sort.Field)
		if err != nil {
			return claimPlan{}, err
		}
		if seen[column] {
			return claimPlan{}, fmt.Errorf("%w: duplicate claim order field %q", mink.ErrInvalidQuery, column)
		}
		seen[column] = true
		order[i] = mink.OrderBy{Field: column, Desc: sort.Desc}
	}
	if order[len(order)-1].Field != key {
		return claimPlan{}, fmt.Errorf("%w: last claim order field must be the repository key", mink.ErrInvalidQuery)
	}
	return claimPlan{
		table: quoteQualifiedTable(r.config.schema, r.config.tableName), key: key,
		lease: lease, now: opts.Now.UTC().Truncate(time.Microsecond), until: until,
		order: order, limit: opts.Limit,
	}, nil
}

func (r *PostgresRepository[T]) claimSQL(opts mink.ClaimOptions) (string, []any, error) {
	p, err := r.prepareClaim(opts)
	if err != nil {
		return "", nil, err
	}
	where, _, err := mink.PreparePredicateUpdate[T](p.key, opts.Eligible, []mink.Assignment{
		mink.Set(p.lease.Token, nil), mink.Set(p.lease.Until, p.until),
	})
	if err != nil {
		return "", nil, err
	}
	var args parameters
	projection := make([]string, len(r.columns))
	for i, column := range r.columns {
		if reason := isValidIdentifier(column); reason != "" {
			return "", nil, fmt.Errorf("%w: column %q %s", mink.ErrInvalidQuery, column, reason)
		}
		projection[i] = qualifiedColumn("q", column)
	}
	query := p.statement(claimSelection{
		source: p.table + " AS q", alias: "q",
		eligible: qualifiedPredicateSQL(where, "q", args.bind), projection: projection,
	}, args.bind)
	return query, args, nil
}

type claimSelection struct {
	source, alias, eligible string
	projection, extra       []string
	assignment              string
}

func (p claimPlan) statement(s claimSelection, bind func(any) string) string {
	order := make([]claimOrder, len(p.order))
	for i, field := range p.order {
		order[i] = claimOrder{s.alias + "." + quoteIdentifier(field.Field), field.Desc}
	}
	s.available(p.lease.Until, bind(p.now))
	limit := bind(p.limit)
	s.assignment = quoteIdentifier(p.lease.Token) + " = gen_random_uuid(), " +
		quoteIdentifier(p.lease.Until) + " = " + bind(p.until) + s.assignment
	return s.statement(p.table, []string{p.key}, order, limit)
}

func (s *claimSelection) available(until, now string) {
	deadline := s.alias + "." + quoteIdentifier(until)
	s.eligible = "(" + s.eligible + ") AND (" + deadline + " IS NULL OR " + deadline + " <= " + now + ")"
}

type claimOrder struct {
	expr string
	desc bool
}

// RETURNING has no ordering guarantee. Carry the original sort keys through
// the update and order by them again, even if a sort field itself changed.
func (s claimSelection) statement(table string, keys []string, sort []claimOrder, limit string) string {
	var selected, order, returning, output, finalOrder []string
	var matches []string
	for i, key := range keys {
		column := quoteIdentifier(key)
		name := fmt.Sprintf("k%d", i)
		selected = append(selected, s.alias+"."+column+" AS "+name)
		matches = append(matches, "q."+column+" = ready."+name)
		s.eligible += " AND " + s.alias + "." + column + "::text <> ''"
	}
	for i, field := range sort {
		alias := fmt.Sprintf("s%d", i)
		dir := ""
		if field.desc {
			dir = " DESC"
		}
		selected = append(selected, field.expr+" AS "+alias)
		order = append(order, field.expr+dir)
		returning = append(returning, "ready."+alias)
		finalOrder = append(finalOrder, alias+dir)
	}
	for i, expr := range s.projection {
		alias := fmt.Sprintf("c%d", i)
		returning = append(returning, expr+" AS "+alias)
		output = append(output, alias)
	}
	return fmt.Sprintf(`WITH ready AS (
		SELECT %s FROM %s
		WHERE %s
		ORDER BY %s LIMIT %s FOR UPDATE OF %s SKIP LOCKED
	), claimed AS (
		UPDATE %s AS q SET %s
		FROM ready WHERE %s
		RETURNING %s
	)
	SELECT %s FROM claimed ORDER BY %s`,
		strings.Join(append(selected, s.extra...), ", "), s.source, s.eligible,
		strings.Join(order, ", "), limit, s.alias, table, s.assignment,
		strings.Join(matches, " AND "), strings.Join(returning, ", "), strings.Join(output, ", "), strings.Join(finalOrder, ", "))
}

// CompleteClaim applies a nonempty guarded patch and clears the active lease.
func (r *PostgresRepository[T]) CompleteClaim(ctx context.Context, lease mink.Lease, guard mink.Predicate, changes ...mink.Assignment) (bool, error) {
	return r.closeClaim(ctx, r.db, lease, &guard, changes)
}

// CompleteClaim finishes a claim inside the caller's transaction.
func (tr *TxRepository[T]) CompleteClaim(ctx context.Context, lease mink.Lease, guard mink.Predicate, changes ...mink.Assignment) (bool, error) {
	return tr.repo.closeClaim(ctx, tr.tx, lease, &guard, changes)
}

// ReleaseClaim clears an active lease without changing the job's state.
func (r *PostgresRepository[T]) ReleaseClaim(ctx context.Context, lease mink.Lease) (bool, error) {
	return r.closeClaim(ctx, r.db, lease, nil, nil)
}

// ReleaseClaim releases a claim inside the caller's transaction.
func (tr *TxRepository[T]) ReleaseClaim(ctx context.Context, lease mink.Lease) (bool, error) {
	return tr.repo.closeClaim(ctx, tr.tx, lease, nil, nil)
}

// RenewClaim extends the active lease to Now + duration without rotating its token.
func (r *PostgresRepository[T]) RenewClaim(ctx context.Context, lease mink.Lease, duration time.Duration) (bool, error) {
	return r.renewClaim(ctx, r.db, lease, duration)
}

// RenewClaim extends a claim inside the caller's transaction.
func (tr *TxRepository[T]) RenewClaim(ctx context.Context, lease mink.Lease, duration time.Duration) (bool, error) {
	return tr.repo.renewClaim(ctx, tr.tx, lease, duration)
}

func (r *PostgresRepository[T]) leaseGuard(lease mink.Lease) (mink.Predicate, error) {
	if lease.ID == "" || lease.Token == "" || lease.Now.IsZero() {
		return mink.Predicate{}, fmt.Errorf("%w: lease requires an ID, token and clock reading", mink.ErrInvalidQuery)
	}
	fields, err := r.leaseFields(lease.Fields)
	if err != nil {
		return mink.Predicate{}, err
	}
	return mink.And(
		mink.Where(fields.Token, mink.FilterOpEq, lease.Token),
		mink.Where(fields.Until, mink.FilterOpGt, lease.Now.UTC().Truncate(time.Microsecond)),
	), nil
}

func (r *PostgresRepository[T]) closeClaim(ctx context.Context, exec dbExecutor, lease mink.Lease, guard *mink.Predicate, changes []mink.Assignment) (bool, error) {
	fence, err := r.leaseGuard(lease)
	if err != nil {
		return false, err
	}
	if guard != nil {
		if len(changes) == 0 {
			return false, fmt.Errorf("%w: completing a claim requires at least one assignment", mink.ErrInvalidQuery)
		}
		fence = mink.And(fence, *guard)
	}
	clearLease := []mink.Assignment{mink.Set(lease.Fields.Token, nil), mink.Set(lease.Fields.Until, nil)}
	return r.updateWhere(ctx, exec, lease.ID, fence, append(clearLease, changes...))
}

func (r *PostgresRepository[T]) renewClaim(ctx context.Context, exec dbExecutor, lease mink.Lease, duration time.Duration) (bool, error) {
	fence, err := r.leaseGuard(lease)
	if err != nil {
		return false, err
	}
	until, err := leaseDeadline(lease.Now, duration)
	if err != nil {
		return false, err
	}
	guard := mink.And(fence, mink.Where(lease.Fields.Until, mink.FilterOpLt, until))
	return r.updateWhere(ctx, exec, lease.ID, guard, []mink.Assignment{mink.Set(lease.Fields.Until, until)})
}
