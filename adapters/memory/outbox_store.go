package memory

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
	"go-mink.dev/adapters"
)

// Ensure interface compliance at compile time
var (
	_ adapters.OutboxStore         = (*OutboxStore)(nil)
	_ adapters.FencedOutboxStore   = (*OutboxStore)(nil)
	_ adapters.SubjectOutboxPurger = (*OutboxStore)(nil)
)

// OutboxStore provides an in-memory implementation of adapters.OutboxStore.
// This is primarily intended for testing and development purposes.
// Note: ScheduleInTx ignores the tx parameter since in-memory storage has no real transactions.
type OutboxStore struct {
	mu          sync.RWMutex
	messages    map[string]*adapters.OutboxMessage
	lastClaimAt time.Time
}

// NewOutboxStore creates a new in-memory OutboxStore.
func NewOutboxStore() *OutboxStore {
	return &OutboxStore{
		messages: make(map[string]*adapters.OutboxMessage),
	}
}

// Schedule stores new pending messages with zero delivery attempts. Explicit
// IDs must be unique within the batch and absent from the store. A duplicate
// rejects the entire batch with adapters.ErrOutboxMessageAlreadyExists.
func (s *OutboxStore) Schedule(ctx context.Context, messages []*adapters.OutboxMessage) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Check the full batch before assigning defaults or changing a live claim.
	ids := make(map[*adapters.OutboxMessage]string, len(messages))
	seen := make(map[string]struct{}, len(messages))
	for _, msg := range messages {
		if msg == nil {
			return adapters.ErrNilOutboxMessage
		}
		if _, repeated := ids[msg]; repeated {
			return adapters.ErrOutboxMessageAlreadyExists
		}
		id := msg.ID
		if id == "" {
			id = uuid.NewString()
		}
		if _, duplicate := seen[id]; duplicate || s.messages[id] != nil {
			return adapters.ErrOutboxMessageAlreadyExists
		}
		seen[id] = struct{}{}
		ids[msg] = id
	}

	now := time.Now()
	for _, msg := range messages {
		msg.ID = ids[msg]
		if msg.CreatedAt.IsZero() {
			msg.CreatedAt = now
		}
		if msg.ScheduledAt.IsZero() {
			msg.ScheduledAt = now
		}
		if msg.MaxAttempts == 0 {
			msg.MaxAttempts = 5
		}
		msg.Status = adapters.OutboxPending
		msg.Attempts = 0

		copied := s.copyMessage(msg)
		s.messages[copied.ID] = copied
	}

	return nil
}

// ScheduleInTx stores outbox messages (tx parameter is ignored for in-memory store).
func (s *OutboxStore) ScheduleInTx(ctx context.Context, _ interface{}, messages []*adapters.OutboxMessage) error {
	return s.Schedule(ctx, messages)
}

// FetchPending atomically claims up to limit pending messages for processing.
func (s *OutboxStore) FetchPending(ctx context.Context, limit int) ([]*adapters.OutboxMessage, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()

	// Collect pending messages sorted by scheduled_at
	var pending []*adapters.OutboxMessage
	for _, msg := range s.messages {
		if msg.Status == adapters.OutboxPending && !msg.ScheduledAt.After(now) {
			pending = append(pending, msg)
		}
	}

	sort.Slice(pending, func(i, j int) bool {
		return pending[i].ScheduledAt.Before(pending[j].ScheduledAt)
	})

	if limit > 0 && len(pending) > limit {
		pending = pending[:limit]
	}

	// An explicit ID may be reused after cleanup. Keep claims distinct even
	// when the clock has not advanced since its previous delivery attempt.
	if len(pending) > 0 {
		if !now.After(s.lastClaimAt) {
			now = s.lastClaimAt.Add(time.Nanosecond)
		}
		s.lastClaimAt = now
	}

	// Claim messages by setting status to Processing
	result := make([]*adapters.OutboxMessage, len(pending))
	for i, msg := range pending {
		msg.Status = adapters.OutboxProcessing
		msg.Attempts++
		msg.LastAttemptAt = &now
		result[i] = s.copyMessage(msg)
	}

	return result, nil
}

// currentClaim must be called with the store locked.
func (s *OutboxStore) currentClaim(claim adapters.OutboxClaim) *adapters.OutboxMessage {
	msg := s.messages[claim.ID]
	if msg == nil || msg.Status != adapters.OutboxProcessing || msg.Attempts != claim.Attempt ||
		msg.LastAttemptAt == nil || !msg.LastAttemptAt.Equal(claim.ClaimedAt) {
		return nil
	}
	return msg
}

// CompleteClaims completes current attempts and reports any stale claims.
func (s *OutboxStore) CompleteClaims(ctx context.Context, claims []adapters.OutboxClaim) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var err error
	now := time.Now()
	for _, claim := range claims {
		msg := s.currentClaim(claim)
		if msg == nil {
			err = adapters.ErrOutboxClaimLost
			continue
		}
		msg.Status = adapters.OutboxCompleted
		msg.ProcessedAt = &now
	}
	return err
}

// FailClaim records a failure only while the attempt still owns the message.
func (s *OutboxStore) FailClaim(ctx context.Context, claim adapters.OutboxClaim, lastErr error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	msg := s.currentClaim(claim)
	if msg == nil {
		return adapters.ErrOutboxClaimLost
	}
	failMessage(msg, lastErr)
	return nil
}

// MarkCompleted marks messages by ID without checking ownership. Workers
// that reclaim messages should use CompleteClaims.
func (s *OutboxStore) MarkCompleted(ctx context.Context, ids []string) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()
	for _, id := range ids {
		msg, exists := s.messages[id]
		if !exists {
			continue
		}
		msg.Status = adapters.OutboxCompleted
		msg.ProcessedAt = &now
	}

	return nil
}

// MarkFailed marks a message by ID without checking ownership. Workers
// that reclaim messages should use FailClaim.
func (s *OutboxStore) MarkFailed(ctx context.Context, id string, lastErr error) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	msg, exists := s.messages[id]
	if !exists {
		return adapters.ErrOutboxMessageNotFound
	}

	failMessage(msg, lastErr)
	return nil
}

func failMessage(msg *adapters.OutboxMessage, lastErr error) {
	msg.Status = adapters.OutboxFailed
	if lastErr != nil {
		msg.LastError = lastErr.Error()
	} else {
		msg.LastError = ""
	}
}

// RetryFailed resets eligible failed messages (below per-message max_attempts or global maxAttempts) to pending.
func (s *OutboxStore) RetryFailed(ctx context.Context, maxAttempts int) (int64, error) {
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	default:
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var count int64
	for _, msg := range s.messages {
		limit := min(maxAttempts, msg.MaxAttempts)
		if msg.Status == adapters.OutboxFailed && msg.Attempts < limit {
			msg.Status = adapters.OutboxPending
			count++
		}
	}

	return count, nil
}

// ReclaimStale resets messages stuck in OutboxProcessing whose last attempt is
// older than olderThan back to pending, recovering messages orphaned when a
// processor crashes between claiming and marking a message.
func (s *OutboxStore) ReclaimStale(ctx context.Context, olderThan time.Duration) (int64, error) {
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	default:
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	cutoff := time.Now().Add(-olderThan)
	var count int64
	for _, msg := range s.messages {
		if msg.Status == adapters.OutboxProcessing && msg.LastAttemptAt != nil && msg.LastAttemptAt.Before(cutoff) {
			msg.Status = adapters.OutboxPending
			count++
		}
	}

	return count, nil
}

// MoveToDeadLetter transitions messages that exceeded per-message max_attempts or global maxAttempts to dead letter.
func (s *OutboxStore) MoveToDeadLetter(ctx context.Context, maxAttempts int) (int64, error) {
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	default:
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var count int64
	for _, msg := range s.messages {
		limit := min(maxAttempts, msg.MaxAttempts)
		if msg.Status == adapters.OutboxFailed && msg.Attempts >= limit {
			msg.Status = adapters.OutboxDeadLetter
			count++
		}
	}

	return count, nil
}

// GetDeadLetterMessages retrieves dead-lettered messages.
func (s *OutboxStore) GetDeadLetterMessages(ctx context.Context, limit int) ([]*adapters.OutboxMessage, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	var result []*adapters.OutboxMessage
	for _, msg := range s.messages {
		if msg.Status == adapters.OutboxDeadLetter {
			result = append(result, s.copyMessage(msg))
			if limit > 0 && len(result) >= limit {
				break
			}
		}
	}

	return result, nil
}

// Cleanup removes old completed messages.
func (s *OutboxStore) Cleanup(ctx context.Context, olderThan time.Duration) (int64, error) {
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	default:
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	cutoff := time.Now().Add(-olderThan)
	var count int64
	for id, msg := range s.messages {
		if msg.Status == adapters.OutboxCompleted && msg.ProcessedAt != nil && !msg.ProcessedAt.After(cutoff) {
			delete(s.messages, id)
			count++
		}
	}

	return count, nil
}

// Initialize is a no-op for the in-memory store.
func (s *OutboxStore) Initialize(ctx context.Context) error {
	return nil
}

// Close is a no-op for the in-memory store.
func (s *OutboxStore) Close() error {
	return nil
}

// DeleteOutboxBySubject removes outbox messages whose AggregateID equals subjectID, for
// GDPR erasure of outbox rows (notably dead-lettered rows whose route Transform emitted a
// decrypted payload). Returns the count removed. Implements adapters.SubjectOutboxPurger.
func (s *OutboxStore) DeleteOutboxBySubject(ctx context.Context, subjectID string) (int64, error) {
	if subjectID == "" {
		return 0, nil
	}
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	default:
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var count int64
	for id, msg := range s.messages {
		if msg.AggregateID == subjectID {
			delete(s.messages, id)
			count++
		}
	}
	return count, nil
}

// Clear removes all messages (useful for testing).
func (s *OutboxStore) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.messages = make(map[string]*adapters.OutboxMessage)
}

// Count returns the total number of messages stored.
func (s *OutboxStore) Count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.messages)
}

// CountByStatus returns the count of messages by status.
func (s *OutboxStore) CountByStatus() map[adapters.OutboxStatus]int {
	s.mu.RLock()
	defer s.mu.RUnlock()

	counts := make(map[adapters.OutboxStatus]int)
	for _, msg := range s.messages {
		counts[msg.Status]++
	}
	return counts
}

// copyMessage creates a deep copy of an OutboxMessage.
func (s *OutboxStore) copyMessage(msg *adapters.OutboxMessage) *adapters.OutboxMessage {
	copied := &adapters.OutboxMessage{
		ID:          msg.ID,
		AggregateID: msg.AggregateID,
		EventType:   msg.EventType,
		Destination: msg.Destination,
		Status:      msg.Status,
		Attempts:    msg.Attempts,
		MaxAttempts: msg.MaxAttempts,
		LastError:   msg.LastError,
		ScheduledAt: msg.ScheduledAt,
		CreatedAt:   msg.CreatedAt,
	}

	if msg.Payload != nil {
		copied.Payload = make([]byte, len(msg.Payload))
		copy(copied.Payload, msg.Payload)
	}

	if msg.Headers != nil {
		copied.Headers = make(map[string]string, len(msg.Headers))
		for k, v := range msg.Headers {
			copied.Headers[k] = v
		}
	}

	if msg.LastAttemptAt != nil {
		t := *msg.LastAttemptAt
		copied.LastAttemptAt = &t
	}

	if msg.ProcessedAt != nil {
		t := *msg.ProcessedAt
		copied.ProcessedAt = &t
	}

	return copied
}
