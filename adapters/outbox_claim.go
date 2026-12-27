package adapters

import (
	"context"
	"errors"
	"time"
)

// ErrOutboxClaimLost means at least one requested delivery attempt no longer
// owns its message. A worker must not retry the update using only a message ID.
var ErrOutboxClaimLost = errors.New("mink: outbox claim lost")

// OutboxClaim identifies one delivery attempt returned by FetchPending.
// The attempt counter advances on every claim, including after reclamation.
type OutboxClaim struct {
	ID        string    `json:"id"`
	Attempt   int       `json:"attempt"`
	ClaimedAt time.Time `json:"claimed_at"`
}

// Claim captures the original attempt before passing a message to a publisher.
func (m *OutboxMessage) Claim() OutboxClaim {
	claim := OutboxClaim{ID: m.ID, Attempt: m.Attempts}
	if m.LastAttemptAt != nil {
		claim.ClaimedAt = *m.LastAttemptAt
	}
	return claim
}

// FencedOutboxStore is an optional extension for processors that reclaim work.
// FetchPending must return a distinct claim on each acquisition and both
// transitions must check ownership and processing status in the same mutation.
// ReclaimStale revokes ownership. A timeout alone does not revoke a claim.
type FencedOutboxStore interface {
	OutboxStore

	// CompleteClaims completes each current claim. If one or more claims no
	// longer match, the others still complete and ErrOutboxClaimLost is returned.
	// Supply each claim once.
	CompleteClaims(ctx context.Context, claims []OutboxClaim) error

	// FailClaim records a delivery failure or returns ErrOutboxClaimLost.
	// Only the resulting failed state is eligible for retry or dead-lettering.
	FailClaim(ctx context.Context, claim OutboxClaim, lastErr error) error
}
