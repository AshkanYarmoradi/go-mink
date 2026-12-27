package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	mink "go-mink.dev"
)

// CheckReady round-trips SELECT 1 without requiring an initialized schema.
// Set a context deadline to bound both pool acquisition and server response.
func CheckReady(ctx context.Context, db *sql.DB) error {
	if db == nil {
		return fmt.Errorf("%w: readiness requires a database", mink.ErrInvalidQuery)
	}
	var one int
	if err := db.QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil {
		return fmt.Errorf("mink/postgres: readiness: %w", errors.Join(err, ctx.Err()))
	}
	if one != 1 {
		return fmt.Errorf("mink/postgres: unexpected readiness response %d", one)
	}
	return nil
}

// ReadDatabaseTime returns the UTC transaction timestamp of a standalone
// statement. On failure it returns the zero time and the database error.
func ReadDatabaseTime(ctx context.Context, db *sql.DB) (time.Time, error) {
	if db == nil {
		return time.Time{}, fmt.Errorf("%w: clock requires a database", mink.ErrInvalidQuery)
	}
	var now time.Time
	if err := db.QueryRowContext(ctx, "SELECT pg_catalog.transaction_timestamp()").Scan(&now); err != nil {
		return time.Time{}, fmt.Errorf("mink/postgres: read database time: %w", errors.Join(err, ctx.Err()))
	}
	return now.UTC(), nil
}
