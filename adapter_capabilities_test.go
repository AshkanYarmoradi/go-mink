package mink_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go-mink.dev"
	"go-mink.dev/adapters"
	"go-mink.dev/adapters/memory"
	"go-mink.dev/middleware/metrics"
	"go-mink.dev/middleware/tracing"
	"go-mink.dev/serializer/msgpack"
	"go-mink.dev/testing/adaptertest"
)

type capabilityStore struct{ *memory.MemoryAdapter }

func (*capabilityStore) RequiresJSONData() bool { return true }

func TestInstrumentedCapabilities(t *testing.T) {
	backend := &capabilityStore{memory.NewAdapter()}
	meter := metrics.New()
	wrapped := meter.WrapEventStore(tracing.NewEventStoreMiddleware(backend, tracing.NewTracer()))
	t.Cleanup(func() { require.NoError(t, wrapped.Close()) })
	require.NoError(t, wrapped.Initialize(t.Context()))
	adaptertest.AssertEventStore(t, wrapped)
	appender, ok := adapters.Resolve[adapters.OutboxAppender](wrapped)
	require.True(t, ok)
	require.Same(t, backend, appender)
	sub, ok := adapters.Resolve[adapters.SubscriptionAdapter](wrapped)
	require.True(t, ok)
	require.Same(t, wrapped, sub)
	page, err := sub.LoadFromPosition(t.Context(), 0, 1)
	require.NoError(t, err)
	require.Len(t, page, 1)
	binary := mink.New(wrapped, mink.WithSerializer(msgpack.NewSerializer()))
	require.ErrorIs(t, binary.Append(t.Context(), "binary", []any{struct{ N int }{1}}), mink.ErrBinarySerializerUnsupported)
	// An opaque store only exposes the methods it declares. The metrics
	// wrapper's existing forwarding methods cannot manufacture a capability.
	plain := struct{ adapters.EventStoreAdapter }{backend}
	limited := meter.WrapEventStore(plain)
	_, ok = adapters.Resolve[adapters.SubscriptionAdapter](limited)
	require.False(t, ok)
	require.False(t, limited.SupportsSubscriptions())
	_, ok = adapters.Resolve[adapters.OutboxAppender](limited)
	require.False(t, ok)
}
