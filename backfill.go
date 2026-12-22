package mink

import (
	"context"
	"fmt"
)

// BackfillRow pairs a read model with the key used to fetch it. The key stays
// independent of any changes the planner makes to its copy of the model.
type BackfillRow[T any] struct {
	ID    string
	Model *T
}

// BackfillRepository supports bounded scans and guarded writes. BackfillPage
// returns at most limit rows in ascending, unique key order, strictly after
// the supplied key. A nil key starts the scan. An empty page ends it.
type BackfillRepository[T any] interface {
	GuardedUpdater
	ValidateUpdate(guard Predicate, changes ...Assignment) error
	BackfillPage(ctx context.Context, after *string, limit int) ([]BackfillRow[T], error)
}

// BackfillPatch describes one guarded write. Return no changes to skip a row.
type BackfillPatch struct {
	Guard   Predicate
	Changes []Assignment
}

// BackfillOptions controls a read-model backfill.
type BackfillOptions struct {
	// BatchSize bounds each read. Zero selects 100 rows.
	BatchSize int
	// After resumes strictly after a previously saved cursor.
	After *string
	// DryRun plans and validates writes without applying them or checkpointing.
	DryRun bool
	// Checkpoint persists the proposed cursor after each complete live batch.
	// An error stops the run and leaves the returned cursor at its prior value.
	Checkpoint func(context.Context, BackfillProgress) error
}

// BackfillProgress records work in this invocation, including a partial batch
// on error. Cursor advances only after a complete live batch and any requested
// checkpoint. Unapplied counts writes that lost their guard or target row.
type BackfillProgress struct {
	Cursor    *string
	Scanned   int64
	Skipped   int64
	Planned   int64
	Applied   int64
	Unapplied int64
}

// RunBackfill visits rows in key order and applies each planned change with
// UpdateWhere. The planner should be side-effect free. A failed guard is counted
// and never retried. Errors stop the run without undoing earlier writes, so
// plans must tolerate replay of the last incomplete batch.
func RunBackfill[T any](ctx context.Context, repo BackfillRepository[T], opts BackfillOptions,
	plan func(context.Context, *T) (BackfillPatch, error),
) (BackfillProgress, error) {
	var progress BackfillProgress
	if isNilValue(repo) || plan == nil || opts.BatchSize < 0 {
		return progress, fmt.Errorf("%w: backfill requires a repository, planner and nonnegative batch size", ErrInvalidQuery)
	}
	if opts.BatchSize == 0 {
		opts.BatchSize = 100
	}
	if opts.After != nil {
		progress.Cursor = new(*opts.After)
	}
	after := progress.Cursor
	for {
		if err := ctx.Err(); err != nil {
			return progress, err
		}
		page, err := repo.BackfillPage(ctx, after, opts.BatchSize)
		if err != nil {
			return progress, fmt.Errorf("mink: read backfill page: %w", err)
		}
		if len(page) == 0 {
			return progress, nil
		}
		last := page[len(page)-1].ID
		if len(page) > opts.BatchSize || (after != nil && last == *after) {
			return progress, fmt.Errorf("%w: invalid backfill page size or cursor", ErrInvalidQuery)
		}
		if err := runBackfillBatch(ctx, repo, page, plan, opts.DryRun, &progress); err != nil {
			return progress, err
		}
		after = new(last)
		if err := progress.checkpoint(ctx, opts, last); err != nil {
			return progress, err
		}
	}
}

func runBackfillBatch[T any](ctx context.Context, repo BackfillRepository[T], page []BackfillRow[T],
	plan func(context.Context, *T) (BackfillPatch, error), dryRun bool, progress *BackfillProgress,
) error {
	for _, row := range page {
		if err := ctx.Err(); err != nil {
			return err
		}
		progress.Scanned++
		patch, err := plan(ctx, row.Model)
		if err != nil {
			return fmt.Errorf("mink: plan backfill row %q: %w", row.ID, err)
		}
		if len(patch.Changes) == 0 {
			progress.Skipped++
			continue
		}
		progress.Planned++
		if dryRun {
			if err := repo.ValidateUpdate(patch.Guard, patch.Changes...); err != nil {
				return fmt.Errorf("mink: validate backfill row %q: %w", row.ID, err)
			}
			continue
		}
		applied, err := repo.UpdateWhere(ctx, row.ID, patch.Guard, patch.Changes...)
		if err != nil {
			return fmt.Errorf("mink: update backfill row %q: %w", row.ID, err)
		}
		if applied {
			progress.Applied++
		} else {
			progress.Unapplied++
		}
	}
	return ctx.Err()
}

func (p *BackfillProgress) checkpoint(ctx context.Context, opts BackfillOptions, last string) error {
	if opts.DryRun {
		return nil
	}
	if opts.Checkpoint != nil {
		proposed := *p
		proposed.Cursor = new(last)
		if err := opts.Checkpoint(ctx, proposed); err != nil {
			return fmt.Errorf("mink: save backfill checkpoint: %w", err)
		}
	}
	p.Cursor = new(last)
	return nil
}
