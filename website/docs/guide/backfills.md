---
title: Read-model backfills
sidebar_position: 11
---

# Read-model backfills

Use `mink.RunBackfill` to populate a new field while live writers keep updating a
projection. It reads a page of models, calls your planner for each row and sends
each proposed patch to `UpdateWhere`. The guard is checked against the row at
write time. A concurrent change can leave a patch unapplied.

## Plan and preview

Suppose a catalog needs a label for products without one. Use a pointer to
distinguish a missing label from an explicitly empty one. Protect the source
revision and the missing label so a newer name or an existing label wins.

```go
type Product struct {
    SKU      string  `mink:"sku,pk"`
    Name     string
    Revision int64
    Label    *string `mink:"label,nullable"`
}

func fillLabel(_ context.Context, row *Product) (mink.BackfillPatch, error) {
    if row.Label != nil {
        return mink.BackfillPatch{}, nil
    }
    return mink.BackfillPatch{
        Guard: mink.And(
            mink.Where("Revision", mink.FilterOpEq, row.Revision),
            mink.Where("Label", mink.FilterOpIsNull, nil),
        ),
        Changes: []mink.Assignment{mink.Set("Label", row.Name)},
    }, nil
}
```

Pass an in-memory or PostgreSQL repository for `Product` as `products`.
Keep the planner free of side effects and treat its input as read-only.

```go
preview, err := mink.RunBackfill(ctx, products, mink.BackfillOptions{
    BatchSize: 250,
    DryRun:    true,
}, fillLabel)
if err != nil {
    return err
}
log.Printf("scanned %d, planned %d, skipped %d", preview.Scanned, preview.Planned, preview.Skipped)
```

A dry run validates the proposed predicates and assignments. It leaves the
rows and cursor unchanged and never calls `Checkpoint`. The planned count
cannot predict guard outcomes, triggers or database constraints.

## Persist a cursor and resume

Store one checkpoint per job in a separate read-model table. The following
function uses a PostgreSQL repository for each table. Call it again with the
same job name after an interruption.

```go
type Checkpoint struct {
    Job    string `mink:"job,pk"`
    LastID string
}

func backfillLabels(ctx context.Context, products *postgres.PostgresRepository[Product],
    checkpoints *postgres.PostgresRepository[Checkpoint],
) (mink.BackfillProgress, error) {
    const job = "catalog-labels-v1"
    opts := mink.BackfillOptions{
        BatchSize: 250,
        Checkpoint: func(ctx context.Context, p mink.BackfillProgress) error {
            return checkpoints.Upsert(ctx, &Checkpoint{Job: job, LastID: *p.Cursor})
        },
    }
    saved, err := checkpoints.Get(ctx, job)
    if err == nil {
        opts.After = &saved.LastID
    } else if !errors.Is(err, mink.ErrNotFound) {
        return mink.BackfillProgress{}, err
    }
    return mink.RunBackfill(ctx, products, opts, fillLabel)
}
```

Use one runner per job. Each page starts strictly after the previous key.
The default batch size is 100. Keys must be unique, immutable, non-null strings.
PostgreSQL uses the key column's order and memory uses Go string order. Keep
the same repository and ordering when resuming. Inserts behind the cursor
need a later pass if live writers do not populate the new field.

The counters cover the current run, including partial work on error.
`Applied` counts accepted writes. `Unapplied` counts a failed guard, missing
row or suppressed update. The runner continues past these rows without
retrying them. Review this count when deciding whether to run another pass.

A planning, validation, write or checkpoint error stops the run. The returned
`Cursor` stays at the last completed batch. Earlier writes may already be
durable, so make plans safe to replay. To keep writes and checkpoints in one
caller-owned PostgreSQL transaction, use `WithTx(tx)` on both repositories.
Resume from the persisted checkpoint after rollback.
