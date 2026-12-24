package mink

import (
	"context"
	"time"
)

// ClaimQueue is an optional repository capability for leasing eligible rows.
// Claim returns at most Limit persisted rows in selection order. Each lease
// has a fresh token. An empty queue returns no rows and no error.
//
// CompleteClaim applies a guarded patch and clears the lease. ReleaseClaim
// only clears the lease. RenewClaim advances its deadline to Now + duration.
// These methods return false, nil for a missing row, expired or superseded
// token, failed guard, or renewal that would not extend the deadline.
//
// Commit a caller-owned transaction before acting on returned work. Delivery
// may be retried after expiry, so external effects must be idempotent.
type ClaimQueue[T any] interface {
	Claim(ctx context.Context, opts ClaimOptions) ([]*T, error)
	CompleteClaim(ctx context.Context, lease Lease, guard Predicate, changes ...Assignment) (bool, error)
	RenewClaim(ctx context.Context, lease Lease, duration time.Duration) (bool, error)
	ReleaseClaim(ctx context.Context, lease Lease) (bool, error)
}

// LeaseFields names the nullable *string token and *time.Time deadline
// fields of a queue model. Use exported field names or mapped columns.
type LeaseFields struct {
	Token string
	Until string
}

// ClaimOptions describes a single batch. Eligible must be nonempty and
// OrderBy must end with the unique repository key. Limit must be positive.
// Rows with a missing deadline or one at or before Now may be claimed.
// Supply a nonzero application clock reading and a positive duration in
// whole microseconds. PostgreSQL truncates Now to microsecond precision.
type ClaimOptions struct {
	Eligible Predicate
	OrderBy  []OrderBy
	Limit    int
	Lease    LeaseFields
	Now      time.Time
	Duration time.Duration
}

// Lease identifies a claimed row and its current token. Supply a fresh
// application clock reading for each operation. Ownership requires Until > Now.
type Lease struct {
	Fields LeaseFields
	ID     string
	Token  string
	Now    time.Time
}
