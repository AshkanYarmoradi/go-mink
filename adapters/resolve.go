package adapters

// EventStoreWrapper opts a transparent decorator into capability discovery.
// Only instrumentation that can safely be bypassed for unsupported operations
// should implement this interface. Authorization and policy layers must expose
// the operations they allow explicitly.
type EventStoreWrapper interface {
	UnwrapEventStore() EventStoreAdapter
}

// Resolve finds an optional capability on an event store. For transparent
// wrappers the underlying store must support T. The outermost implementation
// is preferred to retain any instrumentation for that operation.
func Resolve[T any](store any) (T, bool) {
	var zero, outer T
	found := false
	// Malformed wrappers can form cycles, including non-comparable values.
	for range 64 {
		value, ok := store.(T)
		if ok && !found {
			outer, found = value, true
		}
		wrapper, wrapped := store.(EventStoreWrapper)
		if !wrapped {
			if ok {
				return outer, true
			}
			break
		}
		store = wrapper.UnwrapEventStore()
	}
	return zero, false
}
