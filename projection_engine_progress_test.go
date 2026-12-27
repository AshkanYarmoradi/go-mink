package mink

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go-mink.dev/adapters"
)

func TestProjectionEngine_OpaqueBatchFailureCannotSkip(t *testing.T) {
	engine, store, checkpoints := newTestEngineWithStore()
	appendTestEvents(t, store, 2)
	view := newTestAsyncProjection("opaque", "ProjectionTestEvent")
	view.EnableBatch()
	view.batchApplyErr = errors.New("first event failed")
	opts, skips := poisonCountingOpts()
	opts.RetryPolicy = NoRetry()
	require.NoError(t, engine.RegisterAsync(view, opts))
	worker := engine.asyncProjections[view.Name()]
	// A previous single-event failure must not make an opaque retry skippable.
	worker.setFailedEvent(&StoredEvent{GlobalPosition: 2})
	startEngine(t, engine)
	waitForState(t, engine, view.Name(), ProjectionStateFaulted)
	require.Eventually(t, func() bool { return !worker.supervising.Load() }, time.Second, time.Millisecond)
	require.ErrorIs(t, worker.getLastError(), view.batchApplyErr)
	require.Nil(t, worker.getFailedEvent())
	require.Zero(t, skips.Load())
	position, err := checkpoints.GetCheckpoint(t.Context(), view.Name())
	require.NoError(t, err)
	require.Zero(t, position)
	require.Zero(t, worker.getStatus().LastPosition)
}

func TestProjectionEngine_RetryOnlyFailedCheckpoint(t *testing.T) {
	for _, tt := range []struct {
		name      string
		eventType string
		applied   int
	}{
		{"handled", "ProjectionTestEvent", 2},
		{"filtered", "SomeOtherType", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			engine, store, checkpoints := newTestEngineWithStore()
			appendTestEvents(t, store, 2)
			checkpoints.setErr = errors.New("storage unavailable")
			view := newTestAsyncProjection(tt.name, tt.eventType)
			require.NoError(t, engine.RegisterAsync(view))
			worker := engine.asyncProjections[view.Name()]
			require.ErrorIs(t, engine.processAsyncBatch(t.Context(), worker), checkpoints.setErr)
			require.Nil(t, worker.getFailedEvent())
			require.Zero(t, worker.getStatus().LastPosition)
			require.Len(t, view.Events(), tt.applied)

			checkpoints.setErr = nil
			require.NoError(t, engine.processAsyncBatch(t.Context(), worker))
			require.Len(t, view.Events(), tt.applied)
			require.Equal(t, uint64(2), worker.getStatus().LastPosition)
			position, err := checkpoints.GetCheckpoint(t.Context(), view.Name())
			require.NoError(t, err)
			require.Equal(t, uint64(2), position)
		})
	}
}

func TestProjectionEngine_PoisonSkipRequiresCheckpoint(t *testing.T) {
	engine, store, checkpoints := newTestEngineWithStore()
	appendTestEvents(t, store, 1)
	view := newTestAsyncProjection("skip", "ProjectionTestEvent")
	view.EnableBatch()
	view.batchApplyErr = errors.New("bad payload")
	opts, skips := poisonCountingOpts()
	require.NoError(t, engine.RegisterAsync(view, opts))
	worker := engine.asyncProjections[view.Name()]
	require.ErrorIs(t, engine.processAsyncBatch(t.Context(), worker), view.batchApplyErr)
	checkpoints.setErr = errors.New("disk full")
	require.False(t, engine.handlePoisonEvent(t.Context(), worker, view.batchApplyErr))
	require.Equal(t, int32(1), skips.Load())
	require.Zero(t, worker.getStatus().LastPosition)
	require.ErrorIs(t, worker.getLastError(), checkpoints.setErr)
}

type pausableCheckpoints struct {
	adapters.CheckpointAdapter
	paused atomic.Bool
	err    error
}

func (s *pausableCheckpoints) ProjectionPaused(context.Context, string) (bool, error) {
	return s.paused.Load(), s.err
}

func TestProjectionEngine_MinimalCheckpointsAndStoredPause(t *testing.T) {
	_, store, checkpoints := newTestEngineWithStore()
	appendTestEvents(t, store, 2)
	status := &pausableCheckpoints{CheckpointAdapter: checkpoints}
	status.paused.Store(true)
	engine := NewProjectionEngine(store, WithCheckpointAdapter(status))
	view := newTestAsyncProjection("paused", "ProjectionTestEvent")
	require.NoError(t, status.SetCheckpoint(t.Context(), view.Name(), 1))
	require.NoError(t, engine.RegisterAsync(view))
	require.ErrorIs(t, engine.Rebuild(t.Context(), view.Name()), ErrNotImplemented)
	worker := engine.asyncProjections[view.Name()]
	status.err = errors.New("status unavailable")
	require.ErrorIs(t, engine.processAsyncBatch(t.Context(), worker), status.err)
	status.err = nil
	startEngine(t, engine)
	waitForState(t, engine, view.Name(), ProjectionStatePaused)
	require.Empty(t, view.Events())
	require.NoError(t, engine.Resume(view.Name()))
	require.Equal(t, ProjectionStatePaused, worker.getStatus().State)
	require.NoError(t, engine.Pause(view.Name()))
	status.paused.Store(false)
	require.NoError(t, engine.processAsyncBatch(t.Context(), worker))
	require.Empty(t, view.Events())
	require.NoError(t, engine.Resume(view.Name()))
	require.Eventually(t, func() bool {
		return worker.getStatus().LastPosition == 2
	}, 2*time.Second, time.Millisecond)
	require.Equal(t, ProjectionStateRunning, worker.getStatus().State)
	require.Len(t, view.Events(), 1)
	require.Equal(t, uint64(2), view.Events()[0].GlobalPosition)
}

func TestProjectionEngine_RebuildCheckpointErrorPauses(t *testing.T) {
	engine, store, checkpoints := newTestEngineWithStore()
	appendTestEvents(t, store, 1)
	view := newTestAsyncProjection("rebuild", "ProjectionTestEvent")
	require.NoError(t, engine.RegisterAsync(view))
	checkpoints.setErr = errors.New("disk full")
	require.ErrorIs(t, engine.Rebuild(t.Context(), view.Name()), checkpoints.setErr)
	worker := engine.asyncProjections[view.Name()]
	require.True(t, worker.paused.Load())
	require.Zero(t, worker.getStatus().LastPosition)
}
