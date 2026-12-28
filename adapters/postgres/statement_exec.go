package postgres

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/lib/pq"
)

// ErrStatementHandle means the handle cannot execute this PostgreSQL operation.
var ErrStatementHandle = errors.New("mink/postgres: unsupported statement handle")

// ErrCommitUnknown means the server did not confirm a commit or a definite
// rejection. Reconcile against a durable identifier before considering a retry.
var ErrCommitUnknown = errors.New("mink/postgres: commit outcome unknown")

// Commit ends a caller transaction and marks uncertain outcomes. Statements
// never call Commit on a transaction supplied by the caller.
func Commit(tx *sql.Tx) error {
	if tx == nil {
		return ErrStatementHandle
	}
	return commitOutcome(tx.Commit())
}

func commitOutcome(err error) error {
	if err == nil || errors.Is(err, sql.ErrTxDone) ||
		errors.Is(err, pgx.ErrTxCommitRollback) || errors.Is(err, pq.ErrInFailedTransaction) {
		return err
	}
	state := diagnosticState(err)
	// A server rejection (such as a deferred constraint or serialization
	// failure) is definitive. A lost connection or shutdown can hide success.
	if state != "" && !strings.HasPrefix(state, "08") && !strings.HasPrefix(state, "57P") && state != "40003" {
		return err
	}
	return errors.Join(ErrCommitUnknown, err)
}

// StatementEvent is the complete telemetry payload. It excludes SQL, arguments,
// decoded cells and driver error messages. Outcome is ok, empty or error.
type StatementEvent struct {
	ID, Adapter, Outcome, SQLState string
	Duration                       time.Duration
}

type observerKey struct{}

// WithStatementObserver observes native operations synchronously on completion.
// Scan single rows and close streams so the observer receives their outcomes.
func WithStatementObserver(ctx context.Context, observe func(StatementEvent)) context.Context {
	return context.WithValue(ctx, observerKey{}, observe)
}

type execution struct {
	ctx   context.Context
	event StatementEvent
	start time.Time
	done  bool
}

func (s Statement) start(ctx context.Context) *execution {
	e := &execution{ctx: ctx, start: time.Now()}
	e.event.Adapter = "postgres"
	if operationID.MatchString(s.id) {
		e.event.ID = s.id
	}
	return e
}

func diagnosticState(err error) string {
	state := sqlState(err)
	if len(state) != 5 {
		return ""
	}
	for _, r := range state {
		if (r < '0' || r > '9') && (r < 'A' || r > 'Z') {
			return ""
		}
	}
	return state
}

func (e *execution) finish(err error) {
	if e.done {
		return
	}
	e.done = true
	observe, _ := e.ctx.Value(observerKey{}).(func(StatementEvent))
	if observe == nil {
		return
	}
	e.event.Duration = time.Since(e.start)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		e.event.Outcome = "empty"
	case err != nil:
		e.event.Outcome = "error"
		e.event.SQLState = diagnosticState(err)
	default:
		e.event.Outcome = "ok"
	}
	observe(e.event)
}

// Do not interpolate a driver or decoder message. Those can contain SQL,
// bound values, or even a complete row. Preserve the cause for inspection.
type statementError struct {
	id    string
	cause error
}

func (e *statementError) Error() string { return "mink/postgres: statement " + e.id + " failed" }
func (e *statementError) Unwrap() error { return e.cause }

func (e *execution) wrap(err error) error {
	if err == nil || err == sql.ErrNoRows {
		return err
	}
	if ctxErr := e.ctx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
		err = errors.Join(err, ctxErr)
	}
	return &statementError{e.event.ID, err}
}

func statementHandle(handle any) (dbExecutor, Binding, error) {
	switch h := handle.(type) {
	case *sql.DB:
		if h != nil {
			switch h.Driver().(type) {
			case *stdlib.Driver, *pq.Driver, pq.Driver:
				return h, OnPool, nil
			}
		}
	case *sql.Tx:
		// database/sql exposes no Driver on Tx. As with WithTx the caller
		// must supply a PostgreSQL transaction. Never probe or switch pools.
		if h != nil {
			return h, InTx, nil
		}
	case *sql.Conn:
		if h != nil {
			err := h.Raw(func(driverConn any) error {
				if _, ok := driverConn.(*stdlib.Conn); ok {
					return nil
				}
				// lib/pq's connection type is private.
				if t := reflect.TypeOf(driverConn); t != nil && t.Kind() == reflect.Pointer && t.Elem().PkgPath() == "github.com/lib/pq" {
					return nil
				}
				return ErrStatementHandle
			})
			return h, OnSession, err
		}
	}
	return nil, 0, ErrStatementHandle
}

type beginner interface {
	BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
}

// Exec executes a Command or a privileged Script. Command returns the
// unmodified sql.Result, including zero affected rows. A successful script
// has no aggregate count and returns (nil, nil).
func (s Statement) Exec(ctx context.Context, handle any, args ...any) (result sql.Result, err error) {
	e := s.start(ctx)
	defer func() { e.finish(err); err = e.wrap(err) }()
	db, binding, err := statementHandle(handle)
	if err != nil {
		return nil, err
	}
	shape := Command
	if s.shape == Script {
		shape = Script
	}
	if err = s.validate(shape, binding, len(args)); err != nil {
		return nil, err
	}
	if !s.privileged {
		return db.ExecContext(ctx, s.query.text, args...)
	}
	err = withPrivilegedTx(ctx, db, func(tx *sql.Tx) error {
		if shape == Script {
			return executeMigrationSQL(ctx, tx, s.query.text)
		}
		result, err = tx.ExecContext(ctx, s.query.text, args...)
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// db must come from statementHandle. Leave a caller's transaction open even
// on failure, and commit standalone operations only after checking results.
func withPrivilegedTx(ctx context.Context, db dbExecutor, run func(*sql.Tx) error) error {
	if tx, supplied := db.(*sql.Tx); supplied {
		return run(tx)
	}
	tx, err := db.(beginner).BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := run(tx); err != nil {
		return err
	}
	return Commit(tx)
}

// Row holds the first result of a One statement. Always call Scan.
type Row struct {
	row  *sql.Row
	exec *execution
	err  error
}

// QueryRow binds a One statement. A migration verifier can use its existing
// transaction-scoped query handle here without gaining command access.
func (s Statement) QueryRow(ctx context.Context, handle any, args ...any) *Row {
	r := &Row{exec: s.start(ctx)}
	if verifier, ok := handle.(migrationQueries); ok {
		r.err = s.validate(One, InTx, len(args))
		if r.err == nil {
			r.row = verifier.QueryRowContext(ctx, s.query.text, args...)
		}
	} else {
		db, binding, err := statementHandle(handle)
		if err == nil {
			err = s.validate(One, binding, len(args))
		}
		r.err = err
		if err == nil {
			r.row = db.QueryRowContext(ctx, s.query.text, args...)
		}
	}
	if r.err == nil {
		r.err = r.row.Err()
	}
	if r.err != nil {
		r.exec.finish(r.err)
	}
	return r
}

// Scan returns sql.ErrNoRows for an empty result, including a guarded write
// returning no row. Conversion failures do not imply a write was rolled back.
func (r *Row) Scan(dest ...any) error {
	if r.err == nil {
		r.err = r.row.Scan(dest...)
	}
	r.exec.finish(r.err)
	return r.exec.wrap(r.err)
}

// Rows is a sequential native result. Consume one row at a time and defer Close.
type Rows struct {
	rows    *sql.Rows
	exec    *execution
	scanErr error
}

// Query executes a Many statement without buffering the result in the adapter.
func (s Statement) Query(ctx context.Context, handle any, args ...any) (*Rows, error) {
	e := s.start(ctx)
	db, binding, err := statementHandle(handle)
	if err == nil {
		err = s.validate(Many, binding, len(args))
	}
	if err == nil {
		var rows *sql.Rows
		rows, err = db.QueryContext(ctx, s.query.text, args...)
		if err == nil {
			return &Rows{rows: rows, exec: e}, nil
		}
	}
	e.finish(err)
	return nil, e.wrap(err)
}

// Next advances to the next row. Check Err on exhaustion.
func (r *Rows) Next() bool {
	if r.rows.Next() {
		return true
	}
	r.exec.finish(errors.Join(r.rows.Err(), r.scanErr))
	return false
}

// Scan returns a row-local conversion error. The caller may continue with Next.
func (r *Rows) Scan(dest ...any) error {
	err := r.rows.Scan(dest...)
	if err != nil {
		r.scanErr = err
	}
	return r.exec.wrap(err)
}

// Err reports only terminal errors, independently of Scan.
func (r *Rows) Err() error { return r.exec.wrap(r.rows.Err()) }

// Close releases the stream on early exit. Repeated calls are safe.
func (r *Rows) Close() error {
	err := r.rows.Close()
	r.exec.finish(errors.Join(err, r.rows.Err(), r.scanErr))
	return r.exec.wrap(err)
}
