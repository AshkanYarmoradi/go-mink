package mink_test

import (
	"testing"

	mink "go-mink.dev"
	"go-mink.dev/testing/readmodeltest"
)

func TestInMemoryRepository_InsertIfAbsent(t *testing.T) {
	repo := mink.NewInMemoryRepository(func(order *readmodeltest.Order) string { return order.OrderID })
	readmodeltest.AssertInsertIfAbsent(t, repo, repo)
}
