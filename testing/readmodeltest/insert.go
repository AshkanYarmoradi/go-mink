package readmodeltest

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
)

// InsertRepository provides the operations needed by AssertInsertIfAbsent.
type InsertRepository interface {
	mink.ConditionalInserter[Order]
	Get(context.Context, string) (*Order, error)
}

// AssertInsertIfAbsent verifies duplicate handling and concurrent inserts.
// Both writers must share an empty store. Use independent connections for a
// database or pass the same repository twice for an in-memory implementation.
func AssertInsertIfAbsent(t *testing.T, repo InsertRepository, other mink.ConditionalInserter[Order]) {
	t.Helper()
	t.Run("duplicate preserves the original row", func(t *testing.T) {
		ctx := t.Context()
		order := Order{OrderID: "existing", Note: "first", Ready: true}
		inserted, err := repo.InsertIfAbsent(ctx, &order)
		require.NoError(t, err)
		require.True(t, inserted)
		inserted, err = other.InsertIfAbsent(ctx, &Order{OrderID: order.OrderID, Note: "second"})
		require.NoError(t, err)
		assert.False(t, inserted)
		got, err := repo.Get(ctx, order.OrderID)
		require.NoError(t, err)
		assert.Equal(t, &order, got)
	})

	t.Run("invalid and canceled inserts write nothing", func(t *testing.T) {
		inserted, err := repo.InsertIfAbsent(t.Context(), nil)
		assert.False(t, inserted)
		assert.ErrorIs(t, err, mink.ErrInvalidQuery)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		inserted, err = repo.InsertIfAbsent(ctx, &Order{OrderID: "canceled"})
		assert.False(t, inserted)
		assert.ErrorIs(t, err, context.Canceled)
		_, err = repo.Get(t.Context(), "canceled")
		assert.ErrorIs(t, err, mink.ErrNotFound)
	})

	t.Run("one concurrent insert wins", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		orders := [2]Order{
			{OrderID: "shared", Note: "one", ItemCount: 1},
			{OrderID: "shared", Note: "two", ItemCount: 2},
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		var inserted [2]bool
		var errs [2]error
		for i, writer := range []mink.ConditionalInserter[Order]{repo, other} {
			wg.Go(func() {
				<-start
				inserted[i], errs[i] = writer.InsertIfAbsent(ctx, &orders[i])
			})
		}
		close(start)
		wg.Wait()
		require.NoError(t, errs[0])
		require.NoError(t, errs[1])
		require.NotEqual(t, inserted[0], inserted[1])
		got, err := repo.Get(ctx, "shared")
		require.NoError(t, err)
		if inserted[0] {
			assert.Equal(t, &orders[0], got)
		} else {
			assert.Equal(t, &orders[1], got)
		}
	})
}
