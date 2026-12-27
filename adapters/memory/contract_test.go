package memory_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go-mink.dev/adapters/memory"
	"go-mink.dev/testing/adaptertest"
)

func TestEventStoreContract(t *testing.T) {
	store := memory.NewAdapter()
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	require.NoError(t, store.Initialize(t.Context()))
	adaptertest.AssertEventStore(t, store)
}
