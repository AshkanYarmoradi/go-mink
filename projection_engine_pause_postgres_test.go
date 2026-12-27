package mink_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go-mink.dev"
)

func TestProjectionEngine_StoredPauseAcrossPostgresWorkers(t *testing.T) {
	p := newE2EPG(t, e2eOrderPlaced{})
	const name = "shared"
	require.NoError(t, p.Adapter.SetCheckpoint(p.Ctx, name, 0))
	require.NoError(t, p.Adapter.SetProjectionStatus(p.Ctx, name, "paused"))
	require.NoError(t, p.Store.Append(p.Ctx, "order", []any{e2eOrderPlaced{OrderID: "one"}}))

	var views []*e2eAsyncProjection
	// Each service instance has a separate local view. The operator status
	// must be observed by both before either begins reading events.
	for range 2 {
		view := newE2EAsyncProjection(name, nil)
		views = append(views, view)
		engine := mink.NewProjectionEngine(p.Store, mink.WithCheckpointAdapter(p.Adapter))
		require.NoError(t, engine.RegisterAsync(view))
		require.NoError(t, engine.Start(p.Ctx))
		t.Cleanup(func() { require.NoError(t, engine.Stop(p.Ctx)) })
		require.Eventually(t, func() bool {
			status, err := engine.GetStatus(name)
			return err == nil && status.State == mink.ProjectionStatePaused
		}, 5*time.Second, 5*time.Millisecond)
		require.Empty(t, view.appliedIDs())
	}

	require.NoError(t, p.Adapter.SetProjectionStatus(p.Ctx, name, "active"))
	for _, view := range views {
		require.Eventually(t, func() bool {
			return len(view.appliedIDs()) > 0
		}, 5*time.Second, 5*time.Millisecond)
		require.Equal(t, []string{"one"}, view.appliedIDs())
	}
}
