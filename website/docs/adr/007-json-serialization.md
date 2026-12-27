---
title: "ADR-007: JSON as Default Serialization"
sidebar_position: 7
---

# ADR-007: JSON as Default Serialization

| Status | Date | Deciders |
|--------|------|----------|
| Accepted | 2024-01-15 | Core Team |

## Context

Event data must remain readable across deployments and schema changes.
The default should work with ordinary Go values, allow inspection and
support the reference storage engine. Applications with a different wire
format need to supply a serializer and a compatible store.

## Decision

Use JSON by default. Keep the serialized bytes and the event type separate.
PostgreSQL stores event data in JSONB. Binary serializers require a
byte-oriented backend and compatible processing features.

### Implementation

`mink.SerializeEvent` determines the name with `GetEventType` and calls
`Serializer.Serialize` for the data. A named struct or pointer to one
contributes the Go type name without its package path. The default
`JSONSerializer` uses `encoding/json`. Writing an event does not require
prior registration.

On a read, `JSONSerializer.Deserialize` decodes a registered event into a
value of the registered type. An unknown JSON object falls back to
`map[string]any`. A type switch in an aggregate can miss such a value.
Register the event types in every reader and enable `mink.WithStrictReplay()`
to make `LoadAggregate` report unresolved types.

### Event Registry

```go
package events

import (
    "fmt"

    "go-mink.dev"
)

type OrderPlaced struct {
    OrderID string `json:"orderId"`
}

func Serializer() (*mink.JSONSerializer, error) {
    s := mink.NewJSONSerializer()
    s.RegisterAll(OrderPlaced{})
    s.Register("OrderSubmitted", OrderPlaced{}) // historical name
    if conflicts := s.Registry().Conflicts(); len(conflicts) != 0 {
        return nil, fmt.Errorf("conflicting event names %v", conflicts)
    }
    return s, nil
}
```

Use `mink.WithSerializer(s)` to install this registry. The first binding
wins. Registering another type under the same name records a conflict.
A name supplied to `Register` controls lookup on read. New writes still
derive the name from the Go type, so avoid two event types with the same
short name across packages. Map an old name directly to a new type only
when their stored shapes and meaning are compatible.

### PostgreSQL JSONB Benefits

PostgreSQL can inspect and index JSON fields. JSONB normalizes whitespace,
key ordering and duplicate keys. Compare JSON content on round trips when
checking adapter behavior. Storing exact original bytes requires a different
representation. See [PostgreSQL JSON types](https://www.postgresql.org/docs/17/datatype-json.html).

### Alternative Serializers

A `mink.Serializer` implements `Serialize(event any) ([]byte, error)`
and `Deserialize(data []byte, eventType string) (any, error)`. Configure
serializer-specific registration on that implementation. The store's
`RegisterEvents` helper targets `*mink.JSONSerializer`.

The built-in MessagePack and Protocol Buffers serializers report
`BinaryFormat() == true`. The PostgreSQL adapter reports
`RequiresJSONData() == true`. `mink.New` remembers this mismatch and
the direct store returns `mink.ErrBinarySerializerUnsupported` from
`Append` or `SaveAggregate` before writing. Wrappers must preserve the
optional `mink.BinaryFormatReporter` and `adapters.JSONDataAdapter`
signals. The outbox wrapper currently has separate write methods, so
validate the pairing during configuration. Field encryption also requires
JSON, even on a byte-oriented store.

## Consequences

### Positive

Operators can inspect common event shapes and applications can start with
plain Go structs without a schema compiler.

### Negative

JSON alone cannot enforce domain compatibility. A change can decode
successfully and still change a replayed decision. Unknown event names
and untyped numeric values warrant particular attention.

### Neutral

Choice of a serializer affects persisted data. Rehearse upgrades against
stored fixtures from earlier releases, including any external consumers.

## Schema Evolution

<span id="adding-fields-safe"></span>

### Adding Fields

Old records omit the new field. Define its zero-value meaning or provide an
upcaster that supplies the historical default.

<span id="removing-fields-safe"></span>

### Removing Fields

The default struct decoder can ignore an extra JSON field, but old consumers
may still rely on it. Check downstream readers before removing a writer field.

<span id="renaming-fields-requires-migration"></span>

### Renaming Fields

Keep the original JSON tag when renaming a Go field. If the stored key also
changes, accept the old shape explicitly or register an upcaster.

<span id="changing-types-requires-upcasting"></span>

### Changing Types

Preserve the interpretation of old values. For example, changing a numeric
price to a money object needs an explicit rule for currency and precision.
Test both the upcaster and aggregate replay.

## Performance Comparison

Measure with comparable events on the target hardware. The repository has
package benchmarks with different fixtures. They are useful for regression
tracking within a package. A cross-format decision requires the same payload
and a representative storage and replay workload.

```sh
go test -run '^$' -bench '^BenchmarkSerializer_' -benchmem . ./serializer/msgpack ./serializer/protobuf
```

## Alternatives Considered

### Alternative 1: Protocol Buffers

Available in `serializer/protobuf` for applications with generated message
types and byte-oriented storage.

### Alternative 2: MessagePack

Available in `serializer/msgpack` for applications that prefer a binary
format without generating message definitions.

### Alternative 3: Avro

A separate schema management and resolution policy would be needed. No
Avro serializer ships in the module.

### Alternative 4: BSON

A future document adapter could provide its own storage encoding. The
default library serializer must also work outside that database.

## References

- [Go JSON encoding](https://pkg.go.dev/encoding/json)
- [Event store serialization](../core/event-store.md#serialization)
- [Versioning](../advanced/versioning.md)
