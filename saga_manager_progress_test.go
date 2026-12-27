package mink

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go-mink.dev/adapters"
	"go-mink.dev/adapters/memory"
)

func TestSagaManager_OperationalFailurePreservesCursor(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	db := memory.NewAdapter()
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	store := newMockSagaStore()
	manager := NewSagaManager(New(db), WithSagaStore(store), WithCommandBus(NewCommandBus()))
	manager.RegisterSimple("TestSaga", newTestSaga, "OrderCreated")
	_, err := db.Append(ctx, "stream", []adapters.EventRecord{
		{Type: "Other", Data: []byte("{}")},
		{Type: "OrderCreated", Data: []byte("{}")},
		{Type: "Other", Data: []byte("{}")},
	}, NoStream)
	require.NoError(t, err)
	store.saveError = errors.New("saga storage unavailable")
	require.ErrorIs(t, manager.Start(ctx), store.saveError)
	require.Equal(t, uint64(1), manager.Position())
	store.saveError = nil
	result := manager.StartAsync(ctx)
	defer manager.Stop()
	require.Eventually(t, func() bool { return manager.Position() == 3 }, 2*time.Second, time.Millisecond)
	manager.Stop()
	err = result.WaitWithTimeout(time.Second)
	require.True(t, err == nil || errors.Is(err, context.Canceled))
	require.Equal(t, 2, store.saveCalls)
	_, err = store.Load(ctx, "TestSaga-stream")
	require.NoError(t, err)

	// Storage failures on non-starting events must not look like missing sagas.
	store.findError = errors.New("lookup failed")
	require.ErrorIs(t, manager.ProcessEvent(ctx, StoredEvent{StreamID: "stream", Type: "OrderShipped"}), store.findError)
}

func TestSagaManager_TimeoutReloadChecksCutoffAndStatus(t *testing.T) {
	cutoff := time.Now().Add(-time.Hour)
	for _, tt := range []struct {
		name      string
		status    SagaStatus
		updatedAt time.Time
	}{
		{"refreshed", SagaStatusRunning, cutoff.Add(time.Nanosecond)},
		{"claimed", SagaStatusCompensating, cutoff.Add(-time.Hour)},
		{"settled", SagaStatusCompleted, cutoff.Add(-time.Hour)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := newMockSagaStore()
			manager := NewSagaManager(nil, WithSagaStore(store))
			manager.RegisterSimple("TestSaga", newTestSaga, "OrderCreated")
			candidate := SagaState{ID: "s", Type: "TestSaga", Status: SagaStatusRunning, UpdatedAt: cutoff.Add(-time.Hour)}
			fresh := candidate
			fresh.Status, fresh.UpdatedAt = tt.status, tt.updatedAt
			require.NoError(t, store.Save(t.Context(), &fresh))
			manager.timeoutSaga(t.Context(), "TestSaga", &candidate, cutoff)
			require.Equal(t, 1, store.saveCalls)
		})
	}
}

type simultaneousSagaLoad struct {
	*memory.SagaStore
	loaded  chan struct{}
	release chan struct{}
}

func (s *simultaneousSagaLoad) Load(ctx context.Context, id string) (*SagaState, error) {
	state, err := s.SagaStore.Load(ctx, id)
	s.loaded <- struct{}{}
	select {
	case <-s.release:
		return state, err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestSagaManager_ConcurrentTimeoutClaim(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store := &simultaneousSagaLoad{memory.NewSagaStore(), make(chan struct{}, 2), make(chan struct{})}
	require.NoError(t, store.Save(ctx, &SagaState{ID: "s", Type: "TestSaga", Status: SagaStatusRunning}))
	candidate, err := store.SagaStore.Load(ctx, "s")
	require.NoError(t, err)

	bus := NewCommandBus()
	var dispatched atomic.Int32
	bus.RegisterFunc("Undo", func(context.Context, Command) (CommandResult, error) {
		dispatched.Add(1)
		return NewSuccessResult("s", 1), nil
	})
	done := make(chan struct{}, 2)
	for range 2 {
		manager := NewSagaManager(nil, WithSagaStore(store), WithCommandBus(bus))
		manager.RegisterSimple("TestSaga", func(id string) Saga {
			return &testSaga{SagaBase: NewSagaBase(id, "TestSaga"), compensateToRet: []Command{&testCommand{commandType: "Undo", valid: true}}}
		}, "OrderCreated")
		go func() {
			manager.timeoutSaga(ctx, "TestSaga", candidate, candidate.UpdatedAt)
			done <- struct{}{}
		}()
	}
	// Both managers have read the same version. Only one may dispatch.
	waitForBoth := func(ch <-chan struct{}) {
		t.Helper()
		for range 2 {
			select {
			case <-ch:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
	}
	waitForBoth(store.loaded)
	close(store.release)
	waitForBoth(done)
	require.Equal(t, int32(1), dispatched.Load())
	final, err := store.SagaStore.Load(ctx, "s")
	require.NoError(t, err)
	require.Equal(t, SagaStatusCompensated, final.Status)
}
