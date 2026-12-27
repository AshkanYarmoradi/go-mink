package mink_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go-mink.dev"
	"go-mink.dev/adapters/memory"
)

func TestSagaManager_ResumeMemory(t *testing.T) {
	store := mink.New(memory.NewAdapter())
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	store.RegisterEvents(sagaOrderPlaced{}, sagaPaymentTaken{})
	manager := mink.NewSagaManager(store, mink.WithSagaStore(memory.NewSagaStore()), mink.WithCommandBus(resumeBus()))
	manager.RegisterSimple("OrderSaga", newE2EOrderSaga, "sagaOrderPlaced")
	checkSagaResume(t, store, manager, nil)
}

func TestSagaManager_ResumePostgres(t *testing.T) {
	for _, gap := range []bool{false, true} {
		name := "contiguous"
		if gap {
			name = "gap"
		}
		t.Run(name, func(t *testing.T) {
			p := newE2EPG(t, sagaOrderPlaced{}, sagaPaymentTaken{})
			var reserve func()
			if gap {
				reserve = func() {
					// Reserve a position without inserting an event, as happens on rollback.
					_, err := p.DB.ExecContext(p.Ctx, "SELECT nextval(pg_get_serial_sequence($1, 'global_position'))", p.table("events"))
					require.NoError(t, err)
				}
			}
			checkSagaResume(t, p.Store, newSagaManager(t, p, resumeBus()), reserve)
		})
	}
}

func resumeBus() *mink.CommandBus {
	bus := mink.NewCommandBus()
	bus.RegisterFunc("TakePayment", func(context.Context, mink.Command) (mink.CommandResult, error) {
		return mink.NewSuccessResult("order", 1), nil
	})
	return bus
}

func checkSagaResume(t *testing.T, store *mink.EventStore, manager *mink.SagaManager, reserve func()) {
	t.Helper()
	ctx := t.Context()
	run := func(want uint64) {
		t.Helper()
		result := manager.StartAsync(ctx)
		defer manager.Stop()
		require.Eventually(t, func() bool {
			return manager.Position() == want
		}, 5*time.Second, 5*time.Millisecond)
		manager.Stop()
		err := result.WaitWithTimeout(time.Second)
		require.True(t, err == nil || errors.Is(err, context.Canceled), "unexpected stop error: %v", err)
	}

	require.NoError(t, store.Append(ctx, "order", []any{sagaOrderPlaced{OrderID: "order"}}))
	run(1)
	want := uint64(3)
	if reserve != nil {
		reserve()
		want++
	}
	require.NoError(t, store.Append(ctx, "order", []any{sagaPaymentTaken{OrderID: "order"}}))
	require.NoError(t, store.Append(ctx, "other", []any{sagaOrderPlaced{OrderID: "other"}}))
	run(want)
	state, err := manager.GetSaga(ctx, "OrderSaga-order")
	require.NoError(t, err)
	require.Equal(t, mink.SagaStatusCompleted, state.Status)
	require.Len(t, state.ProcessedEvents, 2)
}
