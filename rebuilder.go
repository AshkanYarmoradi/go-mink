package mink

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// ErrIncompleteRebuild means the feed stopped before the captured replay bound.
// The view may be partial. Reconcile or restart the rebuild before resuming.
var ErrIncompleteRebuild = errors.New("mink: incomplete projection rebuild")

// ProjectionRebuilder rebuilds projections from scratch.
// It replays all events through a projection to reconstruct its read model.
type ProjectionRebuilder struct {
	store           *EventStore
	checkpointStore CheckpointStore
	logger          Logger
	metrics         ProjectionMetrics

	// Configuration
	batchSize int
}

// ProjectionRebuilderOption configures a ProjectionRebuilder.
type ProjectionRebuilderOption func(*ProjectionRebuilder)

// WithRebuilderBatchSize sets the batch size for rebuilding.
func WithRebuilderBatchSize(size int) ProjectionRebuilderOption {
	return func(r *ProjectionRebuilder) {
		r.batchSize = size
	}
}

// WithRebuilderLogger sets the logger for the rebuilder.
func WithRebuilderLogger(logger Logger) ProjectionRebuilderOption {
	return func(r *ProjectionRebuilder) {
		r.logger = logger
	}
}

// WithRebuilderMetrics sets the metrics collector for the rebuilder.
func WithRebuilderMetrics(metrics ProjectionMetrics) ProjectionRebuilderOption {
	return func(r *ProjectionRebuilder) {
		r.metrics = metrics
	}
}

// NewProjectionRebuilder creates a new projection rebuilder.
func NewProjectionRebuilder(store *EventStore, checkpointStore CheckpointStore, opts ...ProjectionRebuilderOption) *ProjectionRebuilder {
	r := &ProjectionRebuilder{
		store:           store,
		checkpointStore: checkpointStore,
		logger:          &noopLogger{},
		metrics:         &noopProjectionMetrics{},
		batchSize:       1000,
	}

	for _, opt := range opts {
		opt(r)
	}

	return r
}

// RebuildProgress tracks the progress of a projection rebuild.
type RebuildProgress struct {
	// ProjectionName is the name of the projection being rebuilt.
	ProjectionName string

	// TotalEvents is the total number of events to process.
	TotalEvents uint64

	// ProcessedEvents is the number of events processed so far.
	ProcessedEvents uint64

	// CurrentPosition is the current global position.
	CurrentPosition uint64

	// StartedAt is when the rebuild started.
	StartedAt time.Time

	// Duration is the elapsed time.
	Duration time.Duration

	// EventsPerSecond is the processing rate.
	EventsPerSecond float64

	// EstimatedRemaining is the estimated time remaining.
	EstimatedRemaining time.Duration

	// Completed indicates if the rebuild is complete.
	Completed bool

	// Error contains any error that occurred.
	Error error
}

// ProgressCallback is called periodically during rebuild with progress updates.
type ProgressCallback func(progress RebuildProgress)

// RebuildOptions configures a projection rebuild.
type RebuildOptions struct {
	// DeleteCheckpoint deletes the existing checkpoint before rebuilding.
	// Default: true
	DeleteCheckpoint bool

	// ClearReadModel calls the projection's Clear method before rebuilding.
	// Only applicable for projections that implement Clearable.
	// Default: true
	ClearReadModel bool

	// ProgressCallback is called periodically with progress updates.
	ProgressCallback ProgressCallback

	// ProgressInterval is how often to call the progress callback.
	// Default: 1 second
	ProgressInterval time.Duration

	// FromPosition starts rebuilding from a specific position.
	// Default: 0 (from beginning)
	FromPosition uint64

	// ToPosition stops rebuilding at a specific position.
	// Default: 0 (through the committed head captured before clearing the view).
	ToPosition uint64
}

// DefaultRebuildOptions returns the default rebuild options.
func DefaultRebuildOptions() RebuildOptions {
	return RebuildOptions{
		DeleteCheckpoint: true,
		ClearReadModel:   true,
		ProgressInterval: time.Second,
	}
}

// Clearable is an interface for projections that can clear their read model.
type Clearable interface {
	// Clear removes all data from the read model.
	Clear(ctx context.Context) error
}

// RebuildAsync rebuilds an async projection from scratch.
func (r *ProjectionRebuilder) RebuildAsync(ctx context.Context, projection AsyncProjection, opts ...RebuildOptions) error {
	options := DefaultRebuildOptions()
	if len(opts) > 0 {
		options = opts[0]
	}

	return r.rebuild(ctx, projection, func(ctx context.Context, events []StoredEvent) error {
		return r.processAsyncBatch(ctx, projection, events)
	}, options)
}

// RebuildInline rebuilds an inline projection from scratch.
func (r *ProjectionRebuilder) RebuildInline(ctx context.Context, projection InlineProjection, opts ...RebuildOptions) error {
	options := DefaultRebuildOptions()
	if len(opts) > 0 {
		options = opts[0]
	}

	return r.rebuild(ctx, projection, func(ctx context.Context, events []StoredEvent) error {
		return r.processInlineBatch(ctx, projection, events)
	}, options)
}

// prepareRebuild resets progress before clearing the view. If either step
// fails, stop and let the caller reconcile the two stores before retrying.
func (r *ProjectionRebuilder) prepareRebuild(ctx context.Context, projection Projection, options RebuildOptions) error {
	if options.DeleteCheckpoint && r.checkpointStore != nil {
		if err := r.checkpointStore.DeleteCheckpoint(ctx, projection.Name()); err != nil {
			return fmt.Errorf("mink: failed to delete checkpoint for %q: %w", projection.Name(), err)
		}
	}
	if !options.ClearReadModel {
		return nil
	}
	clearable, ok := projection.(Clearable)
	if !ok {
		return nil
	}
	r.logger.Info("Clearing read model before rebuild", "projection", projection.Name())
	if err := clearable.Clear(ctx); err != nil {
		return fmt.Errorf("mink: failed to clear read model before rebuild: %w", err)
	}
	return nil
}

// rebuild performs the actual rebuild logic.
func (r *ProjectionRebuilder) rebuild(ctx context.Context, projection Projection, processBatch func(context.Context, []StoredEvent) error, options RebuildOptions) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if resolveFeed(r.store.Adapter()) == nil {
		return ErrSubscriptionNotSupported
	}
	// Capture a finite replay target before deleting a checkpoint or clearing
	// the view. A poll can temporarily return no events below this position.
	upper, err := r.store.GetLastPosition(ctx)
	if err != nil {
		return fmt.Errorf("mink: read rebuild head for %q: %w", projection.Name(), err)
	}
	if options.ToPosition > 0 {
		upper = min(upper, options.ToPosition)
	}
	if err := r.prepareRebuild(ctx, projection, options); err != nil {
		return err
	}
	projectionName := projection.Name()
	r.logger.Info("Starting projection rebuild", "projection", projectionName)
	startTime := time.Now()

	totalEvents := upper - min(upper, options.FromPosition)
	var processedEvents uint64
	currentPosition := options.FromPosition

	// Set up progress reporting
	var progressTicker *time.Ticker
	if options.ProgressCallback != nil && options.ProgressInterval > 0 {
		progressTicker = time.NewTicker(options.ProgressInterval)
		defer progressTicker.Stop()
	}

	// Process events in batches
	for currentPosition < upper {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		// Check progress ticker
		if progressTicker != nil {
			select {
			case <-progressTicker.C:
				options.ProgressCallback(r.buildProgress(projectionName, totalEvents, processedEvents, currentPosition, startTime, false, nil))
			default:
			}
		}

		// Load batch of events
		events, err := r.loadEventsFromPosition(ctx, currentPosition, upper)
		if err != nil {
			return fmt.Errorf("failed to load events: %w", err)
		}

		if len(events) == 0 {
			break
		}

		// Process batch
		if err := processBatch(ctx, events); err != nil {
			return fmt.Errorf("failed to process batch: %w", err)
		}

		// Update position.
		// LoadEventsFromPosition is exclusive (loads events with GlobalPosition >
		// fromPosition), so the next batch must start from the last processed
		// position itself — adding 1 here would skip the event at
		// lastEvent.GlobalPosition+1 at every batch boundary.
		lastEvent := events[len(events)-1]
		currentPosition = lastEvent.GlobalPosition
		processedEvents += uint64(len(events))

		// Save checkpoint periodically
		if r.checkpointStore != nil {
			if err := r.checkpointStore.SetCheckpoint(ctx, projectionName, lastEvent.GlobalPosition); err != nil {
				return fmt.Errorf("mink: failed to save checkpoint for %q at position %d: %w", projectionName, lastEvent.GlobalPosition, err)
			}
		}
	}

	// Final progress callback
	if options.ProgressCallback != nil {
		options.ProgressCallback(r.buildProgress(projectionName, totalEvents, processedEvents, currentPosition, startTime, true, nil))
	}

	r.logger.Info("Projection rebuild completed",
		"projection", projectionName,
		"events", processedEvents,
		"duration", time.Since(startTime))

	return nil
}

// buildProgress creates a RebuildProgress struct.
func (r *ProjectionRebuilder) buildProgress(projectionName string, totalEvents, processedEvents, currentPosition uint64, startTime time.Time, completed bool, err error) RebuildProgress {
	duration := time.Since(startTime)
	var eventsPerSecond float64
	var estimatedRemaining time.Duration

	if duration.Seconds() > 0 {
		eventsPerSecond = float64(processedEvents) / duration.Seconds()
		if eventsPerSecond > 0 && totalEvents > processedEvents {
			remainingEvents := totalEvents - processedEvents
			estimatedRemaining = time.Duration(float64(remainingEvents)/eventsPerSecond) * time.Second
		}
	}

	return RebuildProgress{
		ProjectionName:     projectionName,
		TotalEvents:        totalEvents,
		ProcessedEvents:    processedEvents,
		CurrentPosition:    currentPosition,
		StartedAt:          startTime,
		Duration:           duration,
		EventsPerSecond:    eventsPerSecond,
		EstimatedRemaining: estimatedRemaining,
		Completed:          completed,
		Error:              err,
	}
}

// processAsyncBatch processes a batch using an async projection.
func (r *ProjectionRebuilder) processAsyncBatch(ctx context.Context, projection AsyncProjection, events []StoredEvent) error {
	// Filter events that this projection handles
	var filteredEvents []StoredEvent
	handledEvents := projection.HandledEvents()
	for _, event := range events {
		if ShouldHandleEventType(handledEvents, event.Type) {
			filteredEvents = append(filteredEvents, event)
		}
	}

	if len(filteredEvents) == 0 {
		return nil
	}

	// Try batch processing first
	err := projection.ApplyBatch(ctx, filteredEvents)
	if errors.Is(err, ErrNotImplemented) {
		// Fall back to sequential processing
		for _, event := range filteredEvents {
			if err := projection.Apply(ctx, event); err != nil {
				return err
			}
		}
		return nil
	}

	return err
}

// processInlineBatch processes a batch using an inline projection.
func (r *ProjectionRebuilder) processInlineBatch(ctx context.Context, projection InlineProjection, events []StoredEvent) error {
	handledEvents := projection.HandledEvents()
	for _, event := range events {
		if ShouldHandleEventType(handledEvents, event.Type) {
			if err := projection.Apply(ctx, event); err != nil {
				return err
			}
		}
	}
	return nil
}

// loadEventsFromPosition returns the next batch in (after, through]. A visible
// event beyond the bound proves a sparse range is complete. An empty poll
// below the bound cannot distinguish a temporary gap from missing history.
func (r *ProjectionRebuilder) loadEventsFromPosition(ctx context.Context, after, through uint64) ([]StoredEvent, error) {
	events, err := r.store.LoadEventsFromPosition(ctx, after, r.batchSize)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(events) == 0 {
		return nil, fmt.Errorf("%w: stopped at position %d before target %d", ErrIncompleteRebuild, after, through)
	}
	for i, event := range events {
		if event.GlobalPosition <= after {
			return nil, fmt.Errorf("%w: non-advancing position %d", ErrIncompleteRebuild, event.GlobalPosition)
		}
		if event.GlobalPosition > through {
			events = events[:i]
			break
		}
		after = event.GlobalPosition
	}
	return r.store.decryptStoredEvents(ctx, events)
}

// ParallelRebuilder rebuilds multiple projections in parallel.
type ParallelRebuilder struct {
	rebuilder   *ProjectionRebuilder
	concurrency int
}

// NewParallelRebuilder creates a new parallel rebuilder.
func NewParallelRebuilder(rebuilder *ProjectionRebuilder, concurrency int) *ParallelRebuilder {
	if concurrency < 1 {
		concurrency = 1
	}
	return &ParallelRebuilder{
		rebuilder:   rebuilder,
		concurrency: concurrency,
	}
}

// RebuildAll rebuilds multiple async projections in parallel.
func (pr *ParallelRebuilder) RebuildAll(ctx context.Context, projections []AsyncProjection, opts ...RebuildOptions) error {
	if len(projections) == 0 {
		return nil
	}

	options := DefaultRebuildOptions()
	if len(opts) > 0 {
		options = opts[0]
	}

	var wg sync.WaitGroup
	errCh := make(chan error, len(projections))
	sem := make(chan struct{}, pr.concurrency)

	var failed atomic.Int32

	for _, projection := range projections {
		wg.Add(1)
		go func(p AsyncProjection) {
			defer wg.Done()

			// Check if already failed
			if failed.Load() > 0 {
				return
			}

			// Acquire semaphore
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				errCh <- ctx.Err()
				return
			}

			if err := pr.rebuilder.RebuildAsync(ctx, p, options); err != nil {
				failed.Add(1)
				errCh <- fmt.Errorf("failed to rebuild %s: %w", p.Name(), err)
			}
		}(projection)
	}

	wg.Wait()
	close(errCh)

	// Collect errors
	var errs []error
	for err := range errCh {
		errs = append(errs, err)
	}

	if len(errs) > 0 {
		return errs[0] // Return first error
	}

	return nil
}
