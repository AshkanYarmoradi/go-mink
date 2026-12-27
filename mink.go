// Package mink provides event sourcing and CQRS primitives for Go.
//
// # Quick Start
//
// Applications choose a storage adapter and register event types before replay.
// The in-memory adapter is process-local. For durable storage, use
// [go-mink.dev/adapters/postgres.NewAdapter] with a connection string and
// check [EventStore.Initialize] before accepting traffic.
//
//	type Opened struct{ ID string }
//	store := mink.New(memory.NewAdapter())
//	defer store.Close()
//	store.RegisterEvents(Opened{})
//	if err := store.Initialize(ctx); err != nil {
//		return err
//	}
//	return store.Append(ctx, "Account-1", []any{Opened{ID: "1"}},
//		mink.ExpectVersion(mink.NoStream))
//
// # Defining Events
//
// Use data types representing domain facts. [EventStore.RegisterEvents] gives
// the default JSON serializer a mapping from stored names to concrete values.
// Historical types must be available to a fresh reader before replay.
//
// # Defining Aggregates
//
// Implement [Aggregate] and optionally embed [AggregateBase]. Record new
// events with [AggregateBase.Apply]. Use ApplyEvent to reconstruct state
// without emitting new events during replay.
//
// # Saving and Loading Aggregates
//
// [EventStore.LoadAggregate] replays a stream. [EventStore.SaveAggregate]
// persists pending events with optimistic concurrency. Handle conflicts by
// reloading state and deciding whether the operation is still appropriate.
//
// # Low-Level Event Operations
//
// [EventStore.Load] returns decoded events. [EventStore.LoadRaw] returns
// stored records after an exclusive stream version. [EventStore.ProcessStoredEvent]
// applies the configured read pipeline to a stored record.
//
// # Optimistic Concurrency
//
// Use [ExpectVersion] with [NoStream] for creation, [StreamExists] for an
// existing stream, or a positive current version for compare-and-append.
// [AnyVersion] skips the version condition.
//
// # Metadata
//
// [WithAppendMetadata] supplies correlation, causation, user, tenant and
// custom values. Applications are responsible for authorization and isolation.
//
// # Commands and CQRS
//
// [CommandBus] dispatches commands through configured middleware. Applications
// wire [ProjectionEngine] separately. Inline and live delivery require explicit
// calls. Async processing requires feed and checkpoint capabilities.
//
// # Idempotency
//
// [IdempotencyMiddleware] can reuse a stored outcome for a scoped key. A
// reservation does not combine an application's effects and result persistence
// in one transaction. See [EffectiveIdempotencyKey] before migrating old keys.
package mink

import (
	"runtime/debug"
	"sync"
)

// version can be set with -ldflags "-X go-mink.dev.version=v1.2.3".
var version string

var embeddedVersion = sync.OnceValue(func() string {
	info, _ := debug.ReadBuildInfo()
	return moduleVersion(info)
})

// Version returns the explicit linker label or the go-mink module version
// embedded in the binary. Local replacements and unversioned builds report dev.
func Version() string {
	if version != "" {
		return version
	}
	return embeddedVersion()
}

func moduleVersion(info *debug.BuildInfo) string {
	const path = "go-mink.dev"
	if info == nil {
		return "dev"
	}
	mod := &info.Main
	if mod.Path != path {
		// In an application, the main module's version belongs to the caller.
		mod = nil
		for _, dep := range info.Deps {
			if dep.Path == path {
				mod = dep
				break
			}
		}
		if mod == nil {
			return "dev"
		}
	}
	if mod.Replace != nil {
		mod = mod.Replace
	}
	if mod.Version == "" || mod.Version == "(devel)" {
		return "dev"
	}
	if mod.Path != path {
		return mod.Path + "@" + mod.Version
	}
	return mod.Version
}

// BuildStreamID creates a stream ID from an aggregate type and ID.
// This follows the convention: "{Type}-{ID}"
func BuildStreamID(aggregateType, aggregateID string) string {
	return aggregateType + "-" + aggregateID
}
