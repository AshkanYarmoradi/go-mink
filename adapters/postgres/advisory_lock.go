package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"sync"

	mink "go-mink.dev"
)

// AdvisoryKey identifies a PostgreSQL bigint advisory lock. Construct it with
// BigIntKey, HashText or HashTextExtended to match an existing key space.
type AdvisoryKey struct {
	value any
	seed  *int64
}

// BigIntKey uses the supplied bigint without hashing it.
func BigIntKey(id int64) AdvisoryKey { return AdvisoryKey{value: id} }

// HashText sign-extends PostgreSQL's 32-bit hashtext result to a bigint.
func HashText(text string) AdvisoryKey { return AdvisoryKey{value: text} }

// HashTextExtended derives a 64-bit key with PostgreSQL's hashtextextended.
func HashTextExtended(text string, seed int64) AdvisoryKey {
	return AdvisoryKey{value: text, seed: &seed}
}

func (k AdvisoryKey) expression() (string, []any, error) {
	switch v := k.value.(type) {
	case int64:
		return "$1::bigint", []any{v}, nil
	case string:
		if k.seed == nil {
			return "pg_catalog.hashtext($1)::bigint", []any{v}, nil
		}
		return "pg_catalog.hashtextextended($1, $2)", []any{v, *k.seed}, nil
	default:
		return "", nil, fmt.Errorf("%w: missing advisory key", mink.ErrInvalidQuery)
	}
}

// AdvisoryLockTx waits for a transaction advisory lock until PostgreSQL grants
// it, the context is canceled or a database timeout expires. The caller must
// finish the transaction. An acquisition error may abort it.
func AdvisoryLockTx(ctx context.Context, tx *sql.Tx, key AdvisoryKey) error {
	if tx == nil {
		return fmt.Errorf("%w: advisory lock requires a transaction", mink.ErrInvalidQuery)
	}
	expr, args, err := key.expression()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "SELECT pg_catalog.pg_advisory_xact_lock("+expr+")", args...); err != nil {
		return fmt.Errorf("mink/postgres: transaction advisory lock: %w", errors.Join(err, ctx.Err()))
	}
	return nil
}

// TryAdvisoryLockTx returns false without waiting when another session holds
// the key. A successful lock lasts until the caller commits or rolls back.
func TryAdvisoryLockTx(ctx context.Context, tx *sql.Tx, key AdvisoryKey) (bool, error) {
	if tx == nil {
		return false, fmt.Errorf("%w: advisory lock requires a transaction", mink.ErrInvalidQuery)
	}
	expr, args, err := key.expression()
	if err != nil {
		return false, err
	}
	var held bool
	if err := tx.QueryRowContext(ctx, "SELECT pg_catalog.pg_try_advisory_xact_lock("+expr+")", args...).Scan(&held); err != nil {
		return false, fmt.Errorf("mink/postgres: try transaction advisory lock: %w", errors.Join(err, ctx.Err()))
	}
	return held, nil
}

// SessionLock pins one database connection until Unlock. It must not be copied.
type SessionLock struct {
	mu   sync.Mutex
	conn *sql.Conn
	key  int64
}

// TrySessionLock acquires a session advisory lock on a dedicated connection.
// It returns (nil, nil) on contention. The context bounds pool acquisition and
// the attempt, not the lifetime of a successfully acquired lock. Always call
// Unlock with a live cleanup context.
func TrySessionLock(ctx context.Context, db *sql.DB, key int64) (*SessionLock, error) {
	if db == nil {
		return nil, fmt.Errorf("%w: session lock requires a database", mink.ErrInvalidQuery)
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("mink/postgres: pin advisory connection: %w", err)
	}
	var held bool
	if err := conn.QueryRowContext(ctx, "SELECT pg_catalog.pg_try_advisory_lock($1)", key).Scan(&held); err != nil {
		// The server may have granted the lock before the reply was lost.
		return nil, fmt.Errorf("mink/postgres: try session advisory lock: %w", errors.Join(err, ctx.Err(), discardSession(conn)))
	}
	if !held {
		return nil, conn.Close()
	}
	return &SessionLock{conn: conn, key: key}, nil
}

// Unlock releases the key on its owning connection. It is idempotent and
// discards the connection on any failed or unconfirmed release.
func (l *SessionLock) Unlock(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	conn := l.conn
	if conn == nil {
		return nil
	}
	l.conn = nil
	var released bool
	err := conn.QueryRowContext(ctx, "SELECT pg_catalog.pg_advisory_unlock($1)", l.key).Scan(&released)
	if err == nil && !released {
		err = errors.New("session did not hold the advisory lock")
	}
	if err != nil {
		return fmt.Errorf("mink/postgres: release session advisory lock: %w", errors.Join(err, ctx.Err(), discardSession(conn)))
	}
	return conn.Close()
}

func discardSession(conn *sql.Conn) error {
	// Conn.Close alone would put a potentially locked session back in the pool.
	err := conn.Raw(func(any) error { return driver.ErrBadConn })
	if errors.Is(err, driver.ErrBadConn) || errors.Is(err, sql.ErrConnDone) {
		return nil
	}
	return err
}
