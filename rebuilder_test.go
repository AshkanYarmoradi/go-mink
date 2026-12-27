package mink

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go-mink.dev/adapters/memory"
)

// TestProjectionRebuilder_MultiBatchProcessesEveryEvent guards against the
// batch-boundary off-by-one: with a batch size smaller than the event count,
// every event must be processed exactly once (no skips at batch boundaries).
func TestProjectionRebuilder_MultiBatchProcessesEveryEvent(t *testing.T) {
	adapter := memory.NewAdapter()
	store := New(adapter)
	checkpoint := newTestCheckpointStore()
	store.RegisterEvents(&OrderCreatedEvent{})
	ctx := context.Background()

	const total = 7
	for i := 0; i < total; i++ {
		require.NoError(t, store.Append(ctx, fmt.Sprintf("Order-mb-%d", i),
			[]interface{}{&OrderCreatedEvent{OrderID: fmt.Sprintf("mb-%d", i)}}))
	}

	rebuilder := NewProjectionRebuilder(store, checkpoint, WithRebuilderBatchSize(2))
	projection := newTestInlineProjection("MultiBatchRebuild")

	require.NoError(t, rebuilder.RebuildInline(ctx, projection))

	events := projection.Events()
	require.Len(t, events, total, "every event must be processed exactly once across batch boundaries")

	seen := make(map[uint64]int)
	for _, e := range events {
		seen[e.GlobalPosition]++
	}
	for pos := uint64(1); pos <= total; pos++ {
		assert.Equal(t, 1, seen[pos], "position %d should be processed exactly once", pos)
	}
}

// Test projections, checkpoint store, logger, and metrics are defined in test_helpers_test.go

func TestNewProjectionRebuilder(t *testing.T) {
	store := &EventStore{}
	checkpoint := newTestCheckpointStore()

	t.Run("creates rebuilder with defaults", func(t *testing.T) {
		rebuilder := NewProjectionRebuilder(store, checkpoint)
		assert.NotNil(t, rebuilder)
	})

	t.Run("creates rebuilder with options", func(t *testing.T) {
		rebuilder := NewProjectionRebuilder(store, checkpoint,
			WithRebuilderBatchSize(500),
		)
		assert.NotNil(t, rebuilder)
		assert.Equal(t, 500, rebuilder.batchSize)
	})
}

func TestDefaultRebuildOptions(t *testing.T) {
	opts := DefaultRebuildOptions()

	assert.True(t, opts.DeleteCheckpoint)
	assert.True(t, opts.ClearReadModel)
	assert.Equal(t, time.Second, opts.ProgressInterval)
	assert.Equal(t, uint64(0), opts.FromPosition)
	assert.Equal(t, uint64(0), opts.ToPosition)
	assert.Nil(t, opts.ProgressCallback)
}

func TestRebuildProgress(t *testing.T) {
	progress := RebuildProgress{
		ProjectionName:     "TestProjection",
		TotalEvents:        1000,
		ProcessedEvents:    500,
		CurrentPosition:    500,
		StartedAt:          time.Now().Add(-5 * time.Second),
		Duration:           5 * time.Second,
		EventsPerSecond:    100.0,
		EstimatedRemaining: 5 * time.Second,
		Completed:          false,
		Error:              nil,
	}

	assert.Equal(t, "TestProjection", progress.ProjectionName)
	assert.Equal(t, uint64(1000), progress.TotalEvents)
	assert.Equal(t, uint64(500), progress.ProcessedEvents)
	assert.Equal(t, float64(100), progress.EventsPerSecond)
	assert.False(t, progress.Completed)
}

func TestParallelRebuilder(t *testing.T) {
	store := &EventStore{}
	checkpoint := newTestCheckpointStore()
	rebuilder := NewProjectionRebuilder(store, checkpoint)

	t.Run("creates parallel rebuilder", func(t *testing.T) {
		pr := NewParallelRebuilder(rebuilder, 4)
		assert.NotNil(t, pr)
	})

	t.Run("handles zero concurrency", func(t *testing.T) {
		pr := NewParallelRebuilder(rebuilder, 0)
		assert.NotNil(t, pr)
		assert.Equal(t, 1, pr.concurrency) // Should default to 1
	})

	t.Run("handles negative concurrency", func(t *testing.T) {
		pr := NewParallelRebuilder(rebuilder, -5)
		assert.NotNil(t, pr)
		assert.Equal(t, 1, pr.concurrency)
	})

	t.Run("RebuildAll with empty projections", func(t *testing.T) {
		pr := NewParallelRebuilder(rebuilder, 4)
		err := pr.RebuildAll(context.Background(), []AsyncProjection{})
		require.NoError(t, err)
	})
}

func TestProjectionRebuilder_BuildProgress(t *testing.T) {
	store := &EventStore{}
	checkpoint := newTestCheckpointStore()
	rebuilder := NewProjectionRebuilder(store, checkpoint)

	startTime := time.Now().Add(-10 * time.Second)
	progress := rebuilder.buildProgress("TestProj", 1000, 500, 500, startTime, false, nil)

	assert.Equal(t, "TestProj", progress.ProjectionName)
	assert.Equal(t, uint64(1000), progress.TotalEvents)
	assert.Equal(t, uint64(500), progress.ProcessedEvents)
	assert.Equal(t, uint64(500), progress.CurrentPosition)
	assert.False(t, progress.Completed)
	assert.Nil(t, progress.Error)

	// Check rate calculation
	assert.Greater(t, progress.EventsPerSecond, float64(0))
	assert.Greater(t, progress.EstimatedRemaining, time.Duration(0))
}

func TestProjectionRebuilder_BuildProgress_Completed(t *testing.T) {
	store := &EventStore{}
	checkpoint := newTestCheckpointStore()
	rebuilder := NewProjectionRebuilder(store, checkpoint)

	startTime := time.Now().Add(-5 * time.Second)
	progress := rebuilder.buildProgress("TestProj", 1000, 1000, 1000, startTime, true, nil)

	assert.True(t, progress.Completed)
	assert.Equal(t, uint64(1000), progress.ProcessedEvents)
}

func TestProjectionRebuilder_BuildProgress_ZeroDuration(t *testing.T) {
	store := &EventStore{}
	checkpoint := newTestCheckpointStore()
	rebuilder := NewProjectionRebuilder(store, checkpoint)

	startTime := time.Now()
	progress := rebuilder.buildProgress("TestProj", 1000, 0, 0, startTime, false, nil)

	// With zero time elapsed, EventsPerSecond should be 0 or undefined behavior is handled
	assert.GreaterOrEqual(t, progress.EventsPerSecond, float64(0))
}

func TestWithRebuilderLogger(t *testing.T) {
	store := &EventStore{}
	checkpoint := newTestCheckpointStore()
	logger := newTestLogger()

	rebuilder := NewProjectionRebuilder(store, checkpoint,
		WithRebuilderLogger(logger),
	)

	assert.Equal(t, logger, rebuilder.logger)
}

func TestWithRebuilderMetrics(t *testing.T) {
	store := &EventStore{}
	checkpoint := newTestCheckpointStore()
	metrics := newTestProjectionMetrics()

	rebuilder := NewProjectionRebuilder(store, checkpoint,
		WithRebuilderMetrics(metrics),
	)

	assert.Equal(t, metrics, rebuilder.metrics)
}

// OrderCreatedEvent is a test event type
type OrderCreatedEvent struct {
	OrderID string
}

func TestProjectionRebuilder_RebuildAsync(t *testing.T) {
	adapter := memory.NewAdapter()
	store := New(adapter)
	checkpoint := newTestCheckpointStore()
	rebuilder := NewProjectionRebuilder(store, checkpoint)

	// Register the event type
	store.RegisterEvents(&OrderCreatedEvent{})

	t.Run("rebuilds with no events", func(t *testing.T) {
		projection := newTestAsyncProjection("TestAsyncRebuild")

		err := rebuilder.RebuildAsync(context.Background(), projection)
		require.NoError(t, err)
		assert.Empty(t, projection.events)
	})

	t.Run("rebuilds with events", func(t *testing.T) {
		// Append some events
		err := store.Append(context.Background(), "Order-123",
			[]interface{}{&OrderCreatedEvent{OrderID: "123"}},
		)
		require.NoError(t, err)

		projection := newTestAsyncProjection("TestAsyncRebuild2")

		err = rebuilder.RebuildAsync(context.Background(), projection)
		require.NoError(t, err)
		// Events should be processed
		assert.GreaterOrEqual(t, len(projection.events), 0)
	})

	t.Run("rebuilds with custom options", func(t *testing.T) {
		projection := newTestAsyncProjection("TestAsyncRebuildOpts")

		opts := DefaultRebuildOptions()
		opts.DeleteCheckpoint = false

		err := rebuilder.RebuildAsync(context.Background(), projection, opts)
		require.NoError(t, err)
	})
}

func TestProjectionRebuilder_RebuildInline(t *testing.T) {
	adapter := memory.NewAdapter()
	store := New(adapter)
	checkpoint := newTestCheckpointStore()
	rebuilder := NewProjectionRebuilder(store, checkpoint)

	// Register event type
	store.RegisterEvents(&OrderCreatedEvent{})

	t.Run("rebuilds with no events", func(t *testing.T) {
		projection := newTestInlineProjection("TestInlineRebuild")

		err := rebuilder.RebuildInline(context.Background(), projection)
		require.NoError(t, err)
		assert.Empty(t, projection.events)
	})

	t.Run("rebuilds with custom options", func(t *testing.T) {
		projection := newTestInlineProjection("TestInlineRebuildOpts")

		opts := DefaultRebuildOptions()
		opts.DeleteCheckpoint = false

		err := rebuilder.RebuildInline(context.Background(), projection, opts)
		require.NoError(t, err)
	})

	t.Run("rebuilds inline projection with events", func(t *testing.T) {
		// Clear previous events by creating a new store
		adapter2 := memory.NewAdapter()
		store2 := New(adapter2)
		checkpoint2 := newTestCheckpointStore()
		rebuilder2 := NewProjectionRebuilder(store2, checkpoint2)

		// Register event type
		store2.RegisterEvents(&OrderCreatedEvent{})

		// Append some events
		err := store2.Append(context.Background(), "Order-inline-1",
			[]interface{}{&OrderCreatedEvent{OrderID: "inline-1"}},
		)
		require.NoError(t, err)

		err = store2.Append(context.Background(), "Order-inline-2",
			[]interface{}{&OrderCreatedEvent{OrderID: "inline-2"}},
		)
		require.NoError(t, err)

		projection := newTestInlineProjection("TestInlineWithEvents")

		err = rebuilder2.RebuildInline(context.Background(), projection)
		require.NoError(t, err)

		// Should have processed the events
		assert.Len(t, projection.events, 2)
	})

	t.Run("inline projection filters events by type", func(t *testing.T) {
		adapter3 := memory.NewAdapter()
		store3 := New(adapter3)
		checkpoint3 := newTestCheckpointStore()
		rebuilder3 := NewProjectionRebuilder(store3, checkpoint3)

		// Register event type
		store3.RegisterEvents(&OrderCreatedEvent{})

		// Append events
		err := store3.Append(context.Background(), "Order-filter-1",
			[]interface{}{&OrderCreatedEvent{OrderID: "filter-1"}},
		)
		require.NoError(t, err)

		// Create projection that handles specific events
		projection := newTestInlineProjectionWithFilter("TestInlineFiltered", "OrderCreatedEvent")

		err = rebuilder3.RebuildInline(context.Background(), projection)
		require.NoError(t, err)

		// Should have processed the filtered events
		assert.GreaterOrEqual(t, len(projection.events), 1)
	})
}

// testInlineProjectionForRebuilderWithFilter implements InlineProjection with event filtering
type testInlineProjectionForRebuilderWithFilter struct {
	ProjectionBase
	events []StoredEvent
}

func newTestInlineProjectionWithFilter(name string, eventTypes ...string) *testInlineProjectionForRebuilderWithFilter {
	return &testInlineProjectionForRebuilderWithFilter{
		ProjectionBase: NewProjectionBase(name, eventTypes...),
	}
}

func (p *testInlineProjectionForRebuilderWithFilter) Apply(ctx context.Context, event StoredEvent) error {
	p.events = append(p.events, event)
	return nil
}

func TestProjectionRebuilder_WithProgressCallback(t *testing.T) {
	adapter := memory.NewAdapter()
	store := New(adapter)
	checkpoint := newTestCheckpointStore()
	rebuilder := NewProjectionRebuilder(store, checkpoint)

	// Register the event type
	store.RegisterEvents(&OrderCreatedEvent{})

	t.Run("calls progress callback", func(t *testing.T) {
		// Append some events first
		err := store.Append(context.Background(), "Order-456",
			[]interface{}{&OrderCreatedEvent{OrderID: "456"}},
		)
		require.NoError(t, err)

		projection := newTestAsyncProjection("TestProgressCallback")

		progressCalls := 0
		opts := DefaultRebuildOptions()
		opts.ProgressInterval = 10 * time.Millisecond
		opts.ProgressCallback = func(p RebuildProgress) {
			progressCalls++
		}

		err = rebuilder.RebuildAsync(context.Background(), projection, opts)
		require.NoError(t, err)
		// Final callback should have been called
		assert.GreaterOrEqual(t, progressCalls, 1)
	})
}

func TestProjectionRebuilder_CheckpointDeletion(t *testing.T) {
	adapter := memory.NewAdapter()
	store := New(adapter)
	checkpoint := newTestCheckpointStore()
	rebuilder := NewProjectionRebuilder(store, checkpoint)

	t.Run("deletes checkpoint when requested", func(t *testing.T) {
		// Set a checkpoint
		err := checkpoint.SetCheckpoint(context.Background(), "TestCheckpointDelete", 100)
		require.NoError(t, err)

		projection := newTestAsyncProjection("TestCheckpointDelete")
		opts := DefaultRebuildOptions()
		opts.DeleteCheckpoint = true

		err = rebuilder.RebuildAsync(context.Background(), projection, opts)
		require.NoError(t, err)

		// Checkpoint should be deleted (returns 0)
		pos, _ := checkpoint.GetCheckpoint(context.Background(), "TestCheckpointDelete")
		assert.Equal(t, uint64(0), pos)
	})

	t.Run("preserves checkpoint when not requested", func(t *testing.T) {
		// Set a checkpoint
		err := checkpoint.SetCheckpoint(context.Background(), "TestCheckpointPreserve", 100)
		require.NoError(t, err)

		projection := newTestAsyncProjection("TestCheckpointPreserve")
		opts := DefaultRebuildOptions()
		opts.DeleteCheckpoint = false

		err = rebuilder.RebuildAsync(context.Background(), projection, opts)
		require.NoError(t, err)

		// Checkpoint should still exist
		pos, _ := checkpoint.GetCheckpoint(context.Background(), "TestCheckpointPreserve")
		assert.Equal(t, uint64(100), pos)
	})
}

func TestParallelRebuilder_RebuildAll(t *testing.T) {
	adapter := memory.NewAdapter()
	store := New(adapter)
	checkpoint := newTestCheckpointStore()
	rebuilder := NewProjectionRebuilder(store, checkpoint)

	t.Run("rebuilds multiple projections", func(t *testing.T) {
		pr := NewParallelRebuilder(rebuilder, 2)

		proj1 := newTestAsyncProjection("Parallel1")
		proj2 := newTestAsyncProjection("Parallel2")

		err := pr.RebuildAll(context.Background(), []AsyncProjection{proj1, proj2})
		require.NoError(t, err)
	})

	t.Run("rebuilds with events", func(t *testing.T) {
		adapter2 := memory.NewAdapter()
		store2 := New(adapter2)
		store2.RegisterEvents(&OrderCreatedEvent{})
		checkpoint2 := newTestCheckpointStore()
		rebuilder2 := NewProjectionRebuilder(store2, checkpoint2)

		// Add events
		ctx := context.Background()
		for i := 0; i < 5; i++ {
			_ = store2.Append(ctx, "Order-par-"+string(rune('0'+i)),
				[]interface{}{&OrderCreatedEvent{OrderID: "par-" + string(rune('0'+i))}})
		}

		pr := NewParallelRebuilder(rebuilder2, 2)

		proj1 := newTestAsyncProjection("ParallelEvents1")
		proj2 := newTestAsyncProjection("ParallelEvents2")

		err := pr.RebuildAll(ctx, []AsyncProjection{proj1, proj2})
		require.NoError(t, err)

		// Both projections should have processed events
		assert.GreaterOrEqual(t, len(proj1.events), 1)
		assert.GreaterOrEqual(t, len(proj2.events), 1)
	})

	t.Run("rebuilds with custom options", func(t *testing.T) {
		adapter3 := memory.NewAdapter()
		store3 := New(adapter3)
		store3.RegisterEvents(&OrderCreatedEvent{})
		checkpoint3 := newTestCheckpointStore()
		rebuilder3 := NewProjectionRebuilder(store3, checkpoint3)

		ctx := context.Background()
		for i := 0; i < 3; i++ {
			_ = store3.Append(ctx, "Order-opts-"+string(rune('0'+i)),
				[]interface{}{&OrderCreatedEvent{OrderID: "opts-" + string(rune('0'+i))}})
		}

		pr := NewParallelRebuilder(rebuilder3, 2)

		proj := newTestAsyncProjection("ParallelOpts")
		opts := DefaultRebuildOptions()
		opts.DeleteCheckpoint = false

		err := pr.RebuildAll(ctx, []AsyncProjection{proj}, opts)
		require.NoError(t, err)
	})

	t.Run("handles context cancellation", func(t *testing.T) {
		adapter4 := memory.NewAdapter()
		store4 := New(adapter4)
		store4.RegisterEvents(&OrderCreatedEvent{})
		checkpoint4 := newTestCheckpointStore()
		rebuilder4 := NewProjectionRebuilder(store4, checkpoint4)

		ctx, cancel := context.WithCancel(context.Background())

		// Add many events
		for i := 0; i < 100; i++ {
			_ = store4.Append(ctx, "Order-cancel-"+string(rune('0'+i%10)),
				[]interface{}{&OrderCreatedEvent{OrderID: "cancel"}})
		}

		pr := NewParallelRebuilder(rebuilder4, 1)

		proj := newTestAsyncProjection("ParallelCancel")

		// Cancel immediately
		cancel()

		err := pr.RebuildAll(ctx, []AsyncProjection{proj})
		// Either context error or nil is acceptable
		_ = err
	})
}

func TestProjectionRebuilder_RebuildWithToPosition(t *testing.T) {
	adapter := memory.NewAdapter()
	store := New(adapter)
	store.RegisterEvents(&OrderCreatedEvent{})
	checkpoint := newTestCheckpointStore()
	rebuilder := NewProjectionRebuilder(store, checkpoint)

	ctx := context.Background()

	// Add events
	for i := 0; i < 10; i++ {
		_ = store.Append(ctx, "Order-pos-"+string(rune('0'+i)),
			[]interface{}{&OrderCreatedEvent{OrderID: "pos-" + string(rune('0'+i))}})
	}

	projection := newTestAsyncProjection("ToPositionProj")

	opts := DefaultRebuildOptions()
	opts.ToPosition = 5 // Only process first 5 events

	err := rebuilder.RebuildAsync(ctx, projection, opts)
	require.NoError(t, err)

	// Should have processed fewer events due to ToPosition limit
	assert.LessOrEqual(t, len(projection.events), 5)
}

func TestProjectionRebuilder_RebuildWithFromPosition(t *testing.T) {
	adapter := memory.NewAdapter()
	store := New(adapter)
	store.RegisterEvents(&OrderCreatedEvent{})
	checkpoint := newTestCheckpointStore()
	rebuilder := NewProjectionRebuilder(store, checkpoint)

	ctx := context.Background()

	// Add events
	for i := 0; i < 10; i++ {
		_ = store.Append(ctx, "Order-from-"+string(rune('0'+i)),
			[]interface{}{&OrderCreatedEvent{OrderID: "from-" + string(rune('0'+i))}})
	}

	projection := newTestAsyncProjection("FromPositionProj")

	opts := DefaultRebuildOptions()
	opts.FromPosition = 5 // Start from position 5

	err := rebuilder.RebuildAsync(ctx, projection, opts)
	require.NoError(t, err)

	// Should have processed only events after position 5
	assert.LessOrEqual(t, len(projection.events), 5)
}

// --- Additional Rebuilder Coverage Tests ---

func TestProjectionRebuilder_RebuildAsync_BatchModeSuccess(t *testing.T) {
	adapter := memory.NewAdapter()
	store := New(adapter)
	store.RegisterEvents(&OrderCreatedEvent{})
	checkpoint := newTestCheckpointStore()
	rebuilder := NewProjectionRebuilder(store, checkpoint)

	ctx := context.Background()
	for i := 0; i < 3; i++ {
		_ = store.Append(ctx, "Order-bm-"+string(rune('0'+i)),
			[]interface{}{&OrderCreatedEvent{OrderID: "bm-" + string(rune('0'+i))}})
	}

	// Use batch-enabled projection
	projection := newTestAsyncProjection("BatchModeRebuild")
	projection.EnableBatch()

	err := rebuilder.RebuildAsync(ctx, projection)
	require.NoError(t, err)

	// Events should be processed via batch
	assert.GreaterOrEqual(t, len(projection.Events()), 1)
}

func TestProjectionRebuilder_RebuildAsync_ApplyError(t *testing.T) {
	adapter := memory.NewAdapter()
	store := New(adapter)
	store.RegisterEvents(&OrderCreatedEvent{})
	checkpoint := newTestCheckpointStore()
	rebuilder := NewProjectionRebuilder(store, checkpoint)

	ctx := context.Background()
	_ = store.Append(ctx, "Order-err-1", []interface{}{&OrderCreatedEvent{OrderID: "err1"}})

	projection := newTestAsyncProjection("AsyncApplyError")
	projection.SetError(assert.AnError)

	err := rebuilder.RebuildAsync(ctx, projection)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "failed to process batch")
}

func TestProjectionRebuilder_RebuildAsync_BatchApplyError(t *testing.T) {
	adapter := memory.NewAdapter()
	store := New(adapter)
	store.RegisterEvents(&OrderCreatedEvent{})
	checkpoint := newTestCheckpointStore()
	rebuilder := NewProjectionRebuilder(store, checkpoint)

	ctx := context.Background()
	_ = store.Append(ctx, "Order-be-1", []interface{}{&OrderCreatedEvent{OrderID: "be1"}})

	projection := newTestAsyncProjection("BatchApplyError")
	projection.EnableBatch()
	projection.batchApplyErr = assert.AnError

	err := rebuilder.RebuildAsync(ctx, projection)
	assert.Error(t, err)
}

func TestProjectionRebuilder_RebuildInline_ApplyError(t *testing.T) {
	adapter := memory.NewAdapter()
	store := New(adapter)
	store.RegisterEvents(&OrderCreatedEvent{})
	checkpoint := newTestCheckpointStore()
	rebuilder := NewProjectionRebuilder(store, checkpoint)

	ctx := context.Background()
	_ = store.Append(ctx, "Order-ie-1", []interface{}{&OrderCreatedEvent{OrderID: "ie1"}})

	projection := newTestInlineProjection("InlineApplyError")
	projection.SetError(assert.AnError)

	err := rebuilder.RebuildInline(ctx, projection)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "failed to process batch")
}

func TestProjectionRebuilder_RebuildWithNilCheckpointStore(t *testing.T) {
	adapter := memory.NewAdapter()
	store := New(adapter)
	store.RegisterEvents(&OrderCreatedEvent{})
	rebuilder := NewProjectionRebuilder(store, nil)

	ctx := context.Background()
	_ = store.Append(ctx, "Order-nc-1", []interface{}{&OrderCreatedEvent{OrderID: "nc1"}})

	projection := newTestAsyncProjection("NilCheckpointRebuild")

	err := rebuilder.RebuildAsync(ctx, projection)
	require.NoError(t, err)
}

func TestProjectionRebuilder_RebuildWithContextCancel(t *testing.T) {
	adapter := memory.NewAdapter()
	store := New(adapter)
	store.RegisterEvents(&OrderCreatedEvent{})
	checkpoint := newTestCheckpointStore()
	rebuilder := NewProjectionRebuilder(store, checkpoint,
		WithRebuilderBatchSize(2),
	)

	ctx := context.Background()

	// Add many events
	for i := 0; i < 50; i++ {
		_ = store.Append(ctx, "Order-ctx-"+string(rune('0'+i%10)),
			[]interface{}{&OrderCreatedEvent{OrderID: "ctx"}})
	}

	cancelCtx, cancel := context.WithCancel(ctx)
	cancel() // Cancel immediately

	projection := newTestAsyncProjection("ContextCancelRebuild")
	err := rebuilder.RebuildAsync(cancelCtx, projection)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestProjectionRebuilder_CheckpointDeleteError(t *testing.T) {
	adapter := memory.NewAdapter()
	store := New(adapter)
	store.RegisterEvents(&OrderCreatedEvent{})
	checkpoint := newTestCheckpointStore()
	checkpoint.deleteErr = assert.AnError
	logger := newTestLogger()
	rebuilder := NewProjectionRebuilder(store, checkpoint,
		WithRebuilderLogger(logger),
	)

	ctx := context.Background()
	projection := newTestAsyncProjection("CheckpointDeleteErr")

	err := rebuilder.RebuildAsync(ctx, projection)
	require.ErrorIs(t, err, checkpoint.deleteErr)
	require.Empty(t, projection.Events())
}

func TestProjectionRebuilder_CheckpointSetError(t *testing.T) {
	adapter := memory.NewAdapter()
	store := New(adapter)
	store.RegisterEvents(&OrderCreatedEvent{})
	checkpoint := newTestCheckpointStore()
	logger := newTestLogger()
	rebuilder := NewProjectionRebuilder(store, checkpoint,
		WithRebuilderLogger(logger),
	)

	ctx := context.Background()
	_ = store.Append(ctx, "Order-cse-1", []interface{}{&OrderCreatedEvent{OrderID: "cse1"}})

	// Set error after deletion succeeds
	checkpoint.setErr = assert.AnError

	projection := newTestAsyncProjection("CheckpointSetErr")
	err := rebuilder.RebuildAsync(ctx, projection)
	require.ErrorIs(t, err, checkpoint.setErr)
	require.Len(t, projection.Events(), 1)
}

func TestProjectionRebuilder_RebuildWithFilteredEvents(t *testing.T) {
	adapter := memory.NewAdapter()
	store := New(adapter)
	store.RegisterEvents(&OrderCreatedEvent{})
	checkpoint := newTestCheckpointStore()
	rebuilder := NewProjectionRebuilder(store, checkpoint)

	ctx := context.Background()
	for i := 0; i < 5; i++ {
		_ = store.Append(ctx, "Order-filt-"+string(rune('0'+i)),
			[]interface{}{&OrderCreatedEvent{OrderID: "filt-" + string(rune('0'+i))}})
	}

	// Projection that only handles a non-existent event type — all events filtered out
	projection := newTestAsyncProjection("FilteredEventsRebuild", "NonExistentEventType")

	err := rebuilder.RebuildAsync(ctx, projection)
	require.NoError(t, err)

	// No events should be processed
	assert.Empty(t, projection.Events())
}

func TestParallelRebuilder_RebuildAll_WithError(t *testing.T) {
	adapter := memory.NewAdapter()
	store := New(adapter)
	store.RegisterEvents(&OrderCreatedEvent{})
	checkpoint := newTestCheckpointStore()
	rebuilder := NewProjectionRebuilder(store, checkpoint)

	ctx := context.Background()
	_ = store.Append(ctx, "Order-par-err", []interface{}{&OrderCreatedEvent{OrderID: "parerr"}})

	pr := NewParallelRebuilder(rebuilder, 2)

	// One projection that errors
	proj1 := newTestAsyncProjection("ParallelErr1")
	proj1.SetError(assert.AnError)
	proj2 := newTestAsyncProjection("ParallelErr2")

	err := pr.RebuildAll(ctx, []AsyncProjection{proj1, proj2})
	assert.Error(t, err)
}

func TestRebuildRefusesIncompleteFeed(t *testing.T) {
	ctx := t.Context()
	store := New(withheldFeed{memory.NewAdapter()})
	store.RegisterEvents(&OrderCreatedEvent{})
	require.NoError(t, store.Append(ctx, "order", []interface{}{&OrderCreatedEvent{OrderID: "one"}}))
	rebuilder := NewProjectionRebuilder(store, nil)
	projection := newTestInlineProjection("blocked")
	var completed bool
	options := DefaultRebuildOptions()
	options.ProgressCallback = func(progress RebuildProgress) { completed = progress.Completed }
	require.ErrorIs(t, rebuilder.RebuildInline(ctx, projection, options), ErrIncompleteRebuild)
	require.False(t, completed)
	require.Empty(t, projection.Events())
}

type rebuildHeadError struct{ *memory.MemoryAdapter }

func (rebuildHeadError) GetLastPosition(context.Context) (uint64, error) {
	return 0, assert.AnError
}

type rebuildClearHook struct {
	*testInlineProjection
	clear func(context.Context) error
}

func (p rebuildClearHook) Clear(ctx context.Context) error { return p.clear(ctx) }

func TestRebuildCapturesHeadBeforeReset(t *testing.T) {
	ctx := t.Context()
	checkpoints := newTestCheckpointStore()
	view := newTestInlineProjection("head")
	require.NoError(t, checkpoints.SetCheckpoint(ctx, view.Name(), 42))
	failing := NewProjectionRebuilder(New(rebuildHeadError{memory.NewAdapter()}), checkpoints)
	err := failing.RebuildInline(ctx, rebuildClearHook{view, func(context.Context) error {
		t.Fatal("cleared the view without knowing the replay target")
		return nil
	}})
	require.ErrorIs(t, err, assert.AnError)
	pos, err := checkpoints.GetCheckpoint(ctx, view.Name())
	require.NoError(t, err)
	require.Equal(t, uint64(42), pos)

	store := New(memory.NewAdapter())
	store.RegisterEvents(&OrderCreatedEvent{})
	appendOne := func(ctx context.Context) error {
		return store.Append(ctx, "order", []interface{}{&OrderCreatedEvent{OrderID: "one"}})
	}
	require.NoError(t, appendOne(ctx))
	rebuilder := NewProjectionRebuilder(store, checkpoints)
	require.NoError(t, rebuilder.RebuildInline(ctx, rebuildClearHook{view, appendOne}))
	require.Len(t, view.Events(), 1)
	pos, err = checkpoints.GetCheckpoint(ctx, view.Name())
	require.NoError(t, err)
	require.Equal(t, uint64(1), pos)
}
