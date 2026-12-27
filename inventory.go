package mink

import (
	"context"
	"errors"
	"fmt"

	"go-mink.dev/adapters"
)

// ErrIncompleteInventory means the adapter could not prove that the scan
// reached the end of the committed events. No guarded keys are retired.
var ErrIncompleteInventory = errors.New("mink: incomplete event inventory")

func (s *EventStore) supportsInventory() bool {
	_, snapshot := adapters.Resolve[adapters.EventInventoryAdapter](s.adapter)
	_, feed := adapters.Resolve[adapters.SubscriptionAdapter](s.adapter)
	return snapshot || feed
}

// scanInventory runs finish only after explicit exhaustion, still inside
// the adapter's writer exclusion boundary when retiring keys. Legacy
// subscription adapters must deliver a complete prefix and expose the true
// committed head. Their callers must quiesce writers during governance work.
func (s *EventStore) scanInventory(ctx context.Context, size int, visit func([]StoredEvent) error, finish func() error) error {
	walk := func(page adapters.InventoryPage) error {
		var after uint64
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			batch, err := page(after, size)
			if err != nil {
				return fmt.Errorf("event inventory after %d: %w", after, err)
			}
			if len(batch) == 0 {
				break
			}
			events := make([]StoredEvent, len(batch))
			for i, ev := range batch {
				if ev.GlobalPosition <= after {
					return fmt.Errorf("%w: non-advancing position %d", ErrIncompleteInventory, ev.GlobalPosition)
				}
				after = ev.GlobalPosition
				events[i] = convertStoredEventFromAdapter(ev)
			}
			if err := visit(events); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if finish != nil {
			return finish()
		}
		return nil
	}
	if inv, ok := adapters.Resolve[adapters.EventInventoryAdapter](s.adapter); ok {
		return inv.WithEventInventory(ctx, finish != nil, walk)
	}
	sub, ok := adapters.Resolve[adapters.SubscriptionAdapter](s.adapter)
	if !ok {
		return ErrSubscriptionNotSupported
	}
	return walk(func(after uint64, limit int) ([]adapters.StoredEvent, error) {
		page, err := sub.LoadFromPosition(ctx, after, limit)
		if err != nil || len(page) != 0 {
			return page, err
		}
		head, err := s.GetLastPosition(ctx)
		if err != nil {
			return nil, err
		}
		if after < head {
			return nil, fmt.Errorf("%w: stopped at %d before committed head %d", ErrIncompleteInventory, after, head)
		}
		return nil, nil
	})
}
