package mink_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
	mink "go-mink.dev"
	"go-mink.dev/testing/readmodeltest"
)

func TestInMemoryRepository_ComputedUpdates(t *testing.T) {
	repo := mink.NewInMemoryRepository(func(o *readmodeltest.Order) string { return o.OrderID })
	readmodeltest.AssertComputedUpdates(t, repo)
}

func TestComputedUpdateValidation(t *testing.T) {
	type row struct {
		ID string
		A  int16
		B  int32
		C  uint64
		D  float64
	}
	repo := mink.NewInMemoryRepository(func(o *row) string { return o.ID })
	guard := mink.Where("ID", mink.FilterOpEq, "one")
	for _, a := range []mink.Assignment{
		mink.Increment("A", math.MinInt16-1), mink.Maximum("B", math.MaxInt32+1),
		mink.Increment("C", 1), mink.Maximum("D", 1),
		mink.SetIfNull("A", mink.IntegerExpression{Operand: 1}),
	} {
		require.ErrorIs(t, repo.ValidateUpdate(guard, a), mink.ErrInvalidQuery)
	}
	ctx := t.Context()
	require.NoError(t, repo.Insert(ctx, &row{ID: "one", A: math.MinInt16, B: math.MaxInt32}))
	for _, a := range []mink.Assignment{mink.Increment("A", -1), mink.Increment("B", 1)} {
		got, err := repo.UpdateReturning(ctx, "one", guard, a)
		require.Error(t, err)
		require.Nil(t, got)
	}
}
