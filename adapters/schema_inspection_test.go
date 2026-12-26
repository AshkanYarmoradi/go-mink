package adapters

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIndexInfoUniqueOn(t *testing.T) {
	idx := IndexInfo{Unique: true, Valid: true, Partial: true, KeyColumns: []string{"provider", "ref"}}
	require.True(t, idx.UniqueOn("ref", "provider"))
	require.Equal(t, []string{"provider", "ref"}, idx.KeyColumns)
	for _, columns := range [][]string{nil, {"provider"}, {"provider", "other"}, {"ref", "ref"}, {"ref", "provider", "note"}} {
		require.False(t, idx.UniqueOn(columns...))
	}
	idx.Partial = false
	require.True(t, idx.UniqueOn("provider", "ref"))
	idx.Valid = false
	require.False(t, idx.UniqueOn("provider", "ref"))
	idx.Valid = true
	idx.Unique = false
	require.False(t, idx.UniqueOn("provider", "ref"))
	idx.Unique = true
	idx.KeyColumns = []string{"provider", ""}
	require.False(t, idx.UniqueOn("provider", ""))
	idx.KeyColumns = []string{"ref", "ref"}
	require.False(t, idx.UniqueOn("ref", "ref"))
}
