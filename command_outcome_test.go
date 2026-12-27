package mink

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type panicTypeCommand struct{ CommandBase }

func (panicTypeCommand) CommandType() string { panic("bad command type") }
func (panicTypeCommand) Validate() error     { return nil }

func TestCommandTypePanicDoesNotBlockBus(t *testing.T) {
	b := NewCommandBus()
	require.Panics(t, func() { _, _ = b.Dispatch(t.Context(), panicTypeCommand{}) })
	closed := make(chan error, 1)
	go func() {
		b.Use(ValidationMiddleware())
		closed <- b.Close()
	}()
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("command callback leaked bus lock")
	}
}

func TestIdempotentCommandOutcomes(t *testing.T) {
	failure := errors.New("invalid request")
	for _, tc := range []struct {
		name   string
		result CommandResult
		err    error
	}{
		{"returned", CommandResult{}, failure},
		{"embedded", NewErrorResult(failure), nil},
		{"contradictory", NewSuccessResult("wrong", 1), failure},
		{"canceled", NewSuccessResult("wrong", 1), context.Canceled},
		{"deadline", NewErrorResult(context.DeadlineExceeded), nil},
	} {
		for _, cache := range []bool{false, true} {
			name := tc.name + "/release"
			if cache {
				name = tc.name + "/store"
			}
			t.Run(name, func(t *testing.T) {
				cfg := DefaultIdempotencyConfig(newMockIdempotencyStore())
				cfg.StoreErrors = cache
				calls := 0
				run := IdempotencyMiddleware(cfg)(func(context.Context, Command) (CommandResult, error) {
					calls++
					return tc.result, tc.err
				})
				cmd := idempotencyTestCommand{Value: "test"}
				result, err := run(t.Context(), cmd)
				require.ErrorIs(t, err, tc.err)
				require.False(t, result.IsSuccess())
				require.Error(t, result.Error)
				retry, err := run(t.Context(), cmd)
				require.False(t, retry.IsSuccess())
				if cache {
					require.NoError(t, err)
					require.Equal(t, 1, calls)
					require.ErrorIs(t, retry.Error, ErrCommandAlreadyProcessed)
					require.ErrorContains(t, retry.Error, result.Error.Error())
				} else {
					require.Equal(t, 2, calls)
					require.ErrorIs(t, err, tc.err)
				}
			})
		}
	}
}
