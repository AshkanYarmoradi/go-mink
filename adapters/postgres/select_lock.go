package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	mink "go-mink.dev"
)

// RowLock names the base or inner-joined aliases to lock with FOR UPDATE.
// By default conflicting row locks wait. SkipLocked omits those candidates.
type RowLock struct {
	Of         []string
	SkipLocked bool
}

// SelectForUpdate reads and locks matching rows without changing them.
// From must use WithTx. The caller owns the transaction and holds the locks
// until commit or rollback. DISTINCT and locking a nullable join are invalid.
func SelectForUpdate[R any](ctx context.Context, q SelectQuery, lock RowLock) ([]R, error) {
	tx, ok := q.From.exec.(*sql.Tx)
	if !ok || tx == nil {
		return nil, fmt.Errorf("%w: FOR UPDATE requires WithTx on From", mink.ErrInvalidQuery)
	}
	if q.Distinct {
		return nil, fmt.Errorf("%w: FOR UPDATE cannot use DISTINCT", mink.ErrInvalidQuery)
	}
	p, query, args, err := buildSelect[R](q)
	if err != nil {
		return nil, err
	}
	if len(lock.Of) == 0 {
		return nil, fmt.Errorf("%w: specify at least one FOR UPDATE alias", mink.ErrInvalidQuery)
	}
	// Only validated, non-nullable outer relations may be locked. Removing
	// each target also rejects duplicates.
	targets := map[string]bool{q.From.alias: true}
	for _, join := range q.Joins {
		targets[join.Table.alias] = join.Table.left == nil
	}
	var names []string
	for _, alias := range lock.Of {
		if !targets[alias] {
			return nil, fmt.Errorf("%w: invalid or repeated FOR UPDATE alias %q", mink.ErrInvalidQuery, alias)
		}
		delete(targets, alias)
		names = append(names, quoteIdentifier(alias))
	}
	query += " FOR UPDATE OF " + strings.Join(names, ", ")
	if lock.SkipLocked {
		query += " SKIP LOCKED"
	}
	return selectRows[R](ctx, tx, p, query, args)
}
