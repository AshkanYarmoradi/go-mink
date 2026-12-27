package mink

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInMemoryRepository_SnapshotOwnership(t *testing.T) {
	type item struct {
		ID       string
		Quantity *int
		Data     []byte
		Labels   map[string]string
	}
	makeItem := func() *item {
		return &item{"a", new(4), []byte("one"), map[string]string{"size": "M"}}
	}
	mutate := func(m *item) {
		m.ID = "other"
		*m.Quantity = 9
		m.Data[0] = 'x'
		m.Labels["size"] = "L"
	}
	ctx := t.Context()
	repo := NewInMemoryRepository(func(m *item) string { return m.ID })
	check := func() {
		t.Helper()
		got, err := repo.Get(ctx, "a")
		require.NoError(t, err)
		require.Equal(t, makeItem(), got)
		mutate(got)
	}
	arg := makeItem()
	require.NoError(t, repo.Insert(ctx, arg))
	mutate(arg)
	check()
	check()
	arg = makeItem()
	require.NoError(t, repo.Upsert(ctx, arg))
	mutate(arg)
	check()
	found, err := repo.Find(ctx, Query{})
	require.NoError(t, err)
	require.Len(t, found, 1)
	require.Equal(t, makeItem(), found[0])
	mutate(found[0])
	check()
	require.NoError(t, repo.Clear(ctx))
	arg = makeItem()
	inserted, err := repo.InsertIfAbsent(ctx, arg)
	require.NoError(t, err)
	require.True(t, inserted)
	mutate(arg)
	check()

	var held *item
	require.NoError(t, repo.Update(ctx, "a", func(m *item) {
		held = m
		*m = *makeItem()
	}))
	mutate(held)
	check()
	require.ErrorIs(t, repo.Update(ctx, "a", mutate), ErrInvalidQuery)
	check()
}

func TestInMemoryRepository_SnapshotNilAndEmpty(t *testing.T) {
	type item struct {
		ID     string
		Value  *string
		Labels map[string]string
		Data   []byte
		hidden []string
	}
	repo := NewInMemoryRepository(func(m *item) string { return m.ID })
	for _, row := range []*item{
		{ID: "nil"},
		{ID: "empty", Value: new(""), Labels: map[string]string{}, Data: []byte{}, hidden: []string{"ignored"}},
	} {
		require.NoError(t, repo.Insert(t.Context(), row))
		got, err := repo.Get(t.Context(), row.ID)
		require.NoError(t, err)
		require.Equal(t, row, got)
	}
}
