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
// Both limits are validated before changing either setting. SET LOCAL leaves
// the transaction snapshot unset, so this may run before CreateTableSnapshot.
// The caller should roll back tx if either setting fails.
func SetLocalTimeouts(ctx context.Context, tx *sql.Tx, limits LocalTimeouts) error {
	if tx == nil {
		return ErrStatementHandle
	}
	settings := [...]struct {
		name     string
		duration time.Duration
	}{{"lock_timeout", limits.Lock}, {"statement_timeout", limits.Statement}}
	for _, setting := range settings {
		if setting.duration < 0 || setting.duration%time.Millisecond != 0 || setting.duration.Milliseconds() > math.MaxInt32 {
			return fmt.Errorf("%w: invalid %s in milliseconds", mink.ErrInvalidQuery, setting.name)
		}
	}
	for _, setting := range settings {
		if setting.duration == 0 {
			continue
		}
		// PostgreSQL SET does not accept bind parameters. Render only the
		// validated integer, in the native millisecond unit of both settings.
		ms := SQLPart{text: strconv.FormatInt(setting.duration.Milliseconds(), 10)}
		cmd := Native("admin.local-timeouts", Command, InTx, "SET LOCAL {{}} = {{}}", Ident(setting.name), ms)
		if _, err := cmd.Exec(ctx, tx); err != nil {
			return err
		}
	}
	return ctx.Err()
}
