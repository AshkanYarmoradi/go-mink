package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strconv"
	"time"

	mink "go-mink.dev"
)

// LocalTimeouts bounds individual statements and lock attempts. A zero value
// leaves that setting unchanged. Positive durations must be whole milliseconds
// no greater than PostgreSQL's signed 32-bit millisecond limit.
type LocalTimeouts struct {
	Lock      time.Duration
	Statement time.Duration
}

// SetLocalTimeouts applies the supplied limits until the caller ends tx.
// Both limits are validated before changing either setting.
func SetLocalTimeouts(ctx context.Context, tx *sql.Tx, limits LocalTimeouts) error {
	if tx == nil {
		return ErrStatementHandle
	}
	var settings []SQLPart
	var args []any
	for _, setting := range []struct {
		name     string
		duration time.Duration
	}{{"lock_timeout", limits.Lock}, {"statement_timeout", limits.Statement}} {
		if setting.duration == 0 {
			continue
		}
		if setting.duration < 0 || setting.duration%time.Millisecond != 0 || setting.duration.Milliseconds() > math.MaxInt32 {
			return fmt.Errorf("%w: invalid %s in milliseconds", mink.ErrInvalidQuery, setting.name)
		}
		args = append(args, setting.name, strconv.FormatInt(setting.duration.Milliseconds(), 10))
		settings = append(settings, Fragment("pg_catalog.set_config({{}}, {{}}, true)", Placeholder(len(args)-1), Placeholder(len(args))))
	}
	if len(settings) == 0 {
		return ctx.Err()
	}
	_, err := Native("admin.local-timeouts", Command, InTx, "SELECT {{}}", JoinSQL(", ", settings...)).Exec(ctx, tx, args...)
	return err
}
