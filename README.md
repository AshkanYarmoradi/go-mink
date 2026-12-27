# go-mink 🦫

**The batteries-included Event Sourcing & CQRS toolkit for Go.**

<p align="center">
  <a href="https://pkg.go.dev/go-mink.dev"><img src="https://pkg.go.dev/badge/go-mink.dev.svg" alt="Go Reference"></a>
  <a href="https://goreportcard.com/report/go-mink.dev"><img src="https://goreportcard.com/badge/go-mink.dev" alt="Go Report Card"></a>
  <a href="https://github.com/AshkanYarmoradi/go-mink/actions/workflows/test.yml"><img src="https://github.com/AshkanYarmoradi/go-mink/actions/workflows/test.yml/badge.svg" alt="Build Status"></a>
  <a href="https://codecov.io/gh/AshkanYarmoradi/go-mink"><img src="https://codecov.io/gh/AshkanYarmoradi/go-mink/graph/badge.svg?token=ZCB3IDSI2Q" alt="codecov"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-Apache%202.0-blue.svg" alt="License"></a>
  <a href="https://go.dev/"><img src="https://img.shields.io/badge/Go-1.27.5+-00ADD8?style=flat&logo=go" alt="Go Version"></a>
</p>

<p align="center">
  <a href="https://sonarcloud.io/summary/new_code?id=AshkanYarmoradi_go-mink"><img src="https://sonarcloud.io/api/project_badges/measure?project=AshkanYarmoradi_go-mink&metric=alert_status" alt="Quality Gate Status"></a>
  <a href="https://sonarcloud.io/summary/new_code?id=AshkanYarmoradi_go-mink"><img src="https://sonarcloud.io/api/project_badges/measure?project=AshkanYarmoradi_go-mink&metric=reliability_rating" alt="Reliability Rating"></a>
  <a href="https://sonarcloud.io/summary/new_code?id=AshkanYarmoradi_go-mink"><img src="https://sonarcloud.io/api/project_badges/measure?project=AshkanYarmoradi_go-mink&metric=security_rating" alt="Security Rating"></a>
  <a href="https://sonarcloud.io/summary/new_code?id=AshkanYarmoradi_go-mink"><img src="https://sonarcloud.io/api/project_badges/measure?project=AshkanYarmoradi_go-mink&metric=sqale_rating" alt="Maintainability Rating"></a>
</p>

<p align="center">
  <b><a href="https://go-mink.dev">📖 Documentation</a></b> ·
  <a href="https://go-mink.dev/docs/tutorial/setup">🎓 Tutorial</a> ·
  <a href="examples/">💡 Examples</a> ·
  <a href="https://pkg.go.dev/go-mink.dev">🔎 API Reference</a> ·
  <a href="https://go-mink.dev/docs/roadmap">🗺️ Roadmap</a>
</p>

---

`go-mink` is a Go library for event sourcing and CQRS. It stores events in
versioned streams and can rebuild aggregates by replay. Applications choose
when to update read models, deliver messages and run governance operations.
See the [package map](website/docs/getting-started/architecture.md),
[adapter contract](website/docs/guide/implementing-an-adapter.md) and
[implementation review](website/docs/advanced/architecture-review.md).

> **Why "go-mink"?** Marten (the animal) inspired the .NET library's name, so we picked the mink — another member of the *Mustelidae* family — for its Go cousin. 🦫

## Table of Contents

- [Why Event Sourcing?](#why-event-sourcing)
- [Features](#features)
- [Installation](#installation)
- [Quick Start](#quick-start)
- [How It Fits Together](#how-it-fits-together)
- [Guided Tour](#guided-tour) — CQRS · Projections · Sagas · Outbox · Versioning · Encryption · GDPR · Observability · Testing
- [Examples](#examples)
- [Performance](#performance)
- [Documentation](#documentation)
- [Project Status](#project-status)
- [Contributing](#contributing)
- [Community & Support](#community--support)
- [License](#license)

## Why Event Sourcing?

Use event sourcing when the sequence of business decisions matters. An order
stream can explain which items were added and when an order shipped. Several
read models can derive different views from the same history.

Rebuilding a view depends on the events you kept, the schemas you can still
read and the correctness of your replay cursor. Record actor and reason when
you need them. Plan for duplicate delivery, schema evolution, retention and
the effect of encryption key retirement on replay.

> New to the pattern? Start with the [Introduction](https://go-mink.dev/docs/getting-started/introduction) and the [8-part Blog Series](https://go-mink.dev/docs/blog-series/introduction).

## Features

Check the [capability matrix](website/docs/core/adapters.md) before combining
optional features. PostgreSQL event data requires JSON. Binary serializers
also cannot use JSON field encryption.

| Area | What you get |
|------|--------------|
| 🎯 **Event Store** | Versioned streams, optimistic concurrency, global positions, snapshots, catch-up subscriptions, **filtered feed reads** (by type / stream / category) |
| 🔌 **Adapters** | Production **PostgreSQL** adapter and an **in-memory** adapter for tests — compare [supported operations](website/docs/core/adapters.md) |
| 🧱 **Aggregates** | `AggregateBase` with event application & uncommitted-event tracking |
| 📋 **Command Bus** | Full CQRS dispatch with a composable **middleware** pipeline |
| 🧩 **Middleware** | Validation, recovery, logging, correlation/causation IDs, idempotency, timeout, metrics, tracing, audit |
| 📖 **Projections** | Explicit inline and live delivery, asynchronous polling, checkpoints and rebuilds |
| 📊 **Read Models** | Generic repository + fluent query builder (filter/order/paginate) over memory or PostgreSQL |
| 🔁 **Sagas** | Process managers for long-running workflows with application-defined compensation and optional timeouts |
| 📤 **Outbox** | Optional atomic scheduling with compatible stores and delivery to **Webhook · Kafka · SNS**, with retry & dead-letter |
| 🔄 **Versioning** | Event schema evolution via **upcasting** + a schema-compatibility registry |
| 📦 **Serializers** | JSON (default), **MessagePack**, and **Protobuf** |
| 🔐 **Encryption** | Field-level encryption via **AWS KMS · HashiCorp Vault · local AES-256-GCM** (envelope encryption, per-tenant keys) |
| 🧹 **GDPR Toolkit** | Data **export** (Art. 15/20), **erasure** (Art. 17) via crypto-shredding, **retention** policies, **anonymization**, subject discovery |
| 📝 **Audit Logging** | Optional command auditing with queryable stores and configurable redaction |
| 📈 **Observability** | First-class **Prometheus** metrics and **OpenTelemetry** tracing |
| 🛠️ **CLI** | `mink` — project init, code generation, migrations, projection / stream / feed inspection, diagnostics, GDPR ops |
| 🧪 **Testing** | BDD fixtures, event assertions, projection/saga test harnesses, and fixtures for running services |

## Installation

Requires **Go 1.27.5+**. CI uses the version in `go.mod` on Linux, macOS, and Windows.

```bash
go get go-mink.dev                      # core library (memory adapter included)
go get go-mink.dev/adapters/postgres    # PostgreSQL adapter for production
```

Optionally grab the `mink` CLI for scaffolding and operations:

```bash
go install go-mink.dev/cmd/mink@latest
mink --help
```

## Quick Start

Define events, model an aggregate, and let the store persist and replay them. This runs against the in-memory adapter — no infrastructure required.

```go
package main

import (
	"context"
	"fmt"

	"go-mink.dev"
	"go-mink.dev/adapters/memory"
)

// 1. Events are plain structs — the immutable facts of your domain.
type OrderCreated struct{ OrderID, CustomerID string }
type ItemAdded struct {
	OrderID string
	SKU     string
	Qty     int
}

// 2. An aggregate embeds AggregateBase and applies events to build state.
type Order struct {
	mink.AggregateBase
	CustomerID string
	Items      int
}

func NewOrder(id string) *Order {
	o := &Order{}
	o.SetID(id)
	o.SetType("Order")
	return o
}

func (o *Order) Create(customerID string) error {
	return o.record(OrderCreated{OrderID: o.AggregateID(), CustomerID: customerID})
}

func (o *Order) AddItem(sku string, qty int) error {
	return o.record(ItemAdded{OrderID: o.AggregateID(), SKU: sku, Qty: qty})
}

// Apply records a pending event. ApplyEvent updates the aggregate state.
func (o *Order) record(event any) error {
	if err := o.ApplyEvent(event); err != nil {
		return err
	}
	o.Apply(event)
	return nil
}

// Replay calls ApplyEvent without recording another pending event.
func (o *Order) ApplyEvent(event interface{}) error {
	switch e := event.(type) {
	case OrderCreated:
		o.CustomerID = e.CustomerID
	case ItemAdded:
		o.Items += e.Qty
	}
	return nil
}

func main() {
	ctx := context.Background()
	store := mink.New(memory.NewAdapter())
	defer store.Close()
	store.RegisterEvents(OrderCreated{}, ItemAdded{})

	// Write: emit events and persist them.
	order := NewOrder("order-123")
	if err := order.Create("customer-456"); err != nil {
		panic(err)
	}
	if err := order.AddItem("SKU-001", 2); err != nil {
		panic(err)
	}
	if err := store.SaveAggregate(ctx, order); err != nil {
		panic(err)
	}

	// Read: rebuild state by replaying the stream.
	loaded := NewOrder("order-123")
	if err := store.LoadAggregate(ctx, loaded); err != nil {
		panic(err)
	}
	fmt.Printf("Order for %s has %d items (v%d)\n",
		loaded.CustomerID, loaded.Items, loaded.Version())
	// → Order for customer-456 has 2 items (v2)
}
```

**Using PostgreSQL** requires an explicit initialization step. Supply a
connection string, check setup errors and close the store on shutdown.

```go
func openStore(ctx context.Context, connStr string) (*mink.EventStore, error) {
    adapter, err := postgres.NewAdapter(connStr)
    if err != nil {
        return nil, err
    }
    store := mink.New(adapter)
    if err := store.Initialize(ctx); err != nil {
        _ = store.Close()
        return nil, err
    }
    store.RegisterEvents(OrderCreated{}, ItemAdded{})
    return store, nil
}
```

The core tables and companion stores have separate lifecycle requirements.
Check the [adapter capabilities](website/docs/core/adapters.md) before
switching backends or adding instrumentation wrappers.

## How It Fits Together

Commands flow through a middleware pipeline into handlers that load aggregates and emit events. The projection engine and sagas need explicit setup. The outbox processor reads scheduled messages from an outbox store.

```mermaid
flowchart LR
    CMD[Commands] --> BUS
    subgraph BUS[Command Bus]
      direction TB
      MW[validation · idempotency · correlation<br/>audit · metrics · tracing · recovery]
    end
    BUS --> H[Handlers]
    H --> AGG[Aggregates]
    AGG -- events --> ES[(Event Store<br/>optimistic concurrency)]
    ES -->|async catch-up| PE[Projection Engine]
    ES --> SM[Saga Manager]
    ES -->|optional scheduling| OS[(Outbox store)] --> OP[Outbox Processor]
    PE --> RM[(Read Models)]
    SM -- compensation --> BUS
    OP --> EXT[Kafka · Webhooks · SNS]
```

- **Command Bus** dispatches commands through middleware to handlers ([`bus.go`](bus.go), [`middleware.go`](middleware.go)).
- **Aggregates** run domain logic and produce events ([`aggregate.go`](aggregate.go)).
- **Event Store** appends events with optimistic concurrency and replays them ([`store.go`](store.go)).
- **Projection Engine** builds read models — inline, async, or live ([`projection_engine.go`](projection_engine.go)).
- **Saga Manager** orchestrates multi-step workflows and compensates on failure ([`saga_manager.go`](saga_manager.go)).
- **Outbox Processor** sends scheduled messages to external systems and retries failures ([`outbox_processor.go`](outbox_processor.go)).

Full write-up in the [Architecture guide](https://go-mink.dev/docs/getting-started/architecture).

## Guided Tour

These excerpts show individual integration points. The linked examples contain the surrounding types, imports and setup.

<details>
<summary><b>⚙️ CQRS with the Command Bus</b></summary>

```go
// Middleware handles validation and idempotency for this bus.
type CreateOrder struct {
	mink.CommandBase
	CustomerID string `json:"customerId"`
}

func (c CreateOrder) CommandType() string { return "CreateOrder" }
func (c CreateOrder) Validate() error {
	if c.CustomerID == "" {
		return mink.NewValidationError("CreateOrder", "CustomerID", "required")
	}
	return nil
}

bus := mink.NewCommandBus()
bus.Use(mink.RecoveryMiddleware())        // panics → errors
bus.Use(mink.ValidationMiddleware())      // reject invalid commands
bus.Use(mink.CorrelationIDMiddleware(nil))

// Reuse a recorded result while the scoped idempotency key remains valid.
idem := memory.NewIdempotencyStore()
bus.Use(mink.IdempotencyMiddleware(mink.DefaultIdempotencyConfig(idem)))

bus.RegisterFunc("CreateOrder", func(ctx context.Context, cmd mink.Command) (mink.CommandResult, error) {
	// Replace this stub with a handler that loads and saves the aggregate.
	return mink.NewSuccessResult("order-123", 1), nil
})

result, err := bus.Dispatch(ctx, CreateOrder{CustomerID: "cust-456"})
```

See the [`cqrs`](examples/cqrs) example and the [Advanced Patterns guide](https://go-mink.dev/docs/advanced/advanced-patterns).
</details>

<details>
<summary><b>📖 Projections & Read Models</b></summary>

Register a projection and arrange delivery. For inline projections, call `ProcessInlineProjections` with stored events. If it fails after the append, the events remain committed. Query the resulting view through its repository.

```go
type OrderSummary struct {
	OrderID   string
	Status    string
	ItemCount int
	Total     float64
}

func pending(ctx context.Context, repo *mink.InMemoryRepository[OrderSummary]) ([]*OrderSummary, error) {
	query := mink.NewQuery().
		Where("Status", mink.FilterOpEq, "Pending").
		OrderByDesc("Total").
		WithLimit(10).
		Build()
	return repo.Find(ctx, query)
}
```

See the [`projections`](examples/projections) example and the [Read Models guide](https://go-mink.dev/docs/core/read-models).
</details>

<details>
<summary><b>🔁 Sagas / Process Managers</b></summary>

A saga decides what to do when a workflow succeeds or fails. Implement
`HandleEvent` to return the next commands and `Compensate` for corrective
actions. A refund is a new operation that can itself fail. Make those commands
idempotent and [check the resume boundary](website/docs/advanced/architecture-review.md)
when recovering from an interruption.

See the [`sagas`](examples/sagas) example and the [Sagas section](https://go-mink.dev/docs/advanced/advanced-patterns).
</details>

<details>
<summary><b>📤 Outbox — reliable publishing to Kafka / Webhooks / SNS</b></summary>

```go
store := mink.New(memory.NewAdapter())
defer store.Close()
store.RegisterEvents(OrderCreated{})
outboxStore := memory.NewOutboxStore()
es := mink.NewEventStoreWithOutbox(store, outboxStore, []mink.OutboxRoute{
	{EventTypes: []string{"OrderCreated"}, Destination: "webhook:https://partner.example.com/events"},
})
event := OrderCreated{OrderID: "123", CustomerID: "456"}
if err := es.Append(ctx, "Order-123", []any{event}, mink.ExpectVersion(mink.NoStream)); err != nil {
	return err
}

processor := mink.NewOutboxProcessor(outboxStore,
	mink.WithPublisher(webhook.New()),
	mink.WithPollInterval(time.Second),
)
if err := processor.Start(ctx); err != nil {
	return err
}
defer processor.Stop(ctx)
// Wait for service shutdown.
<-ctx.Done()
```

This example uses process-local storage. For durable atomic scheduling, use a
PostgreSQL outbox constructed from the same pool and check
`adapters.Resolve[adapters.OutboxAppender](store.Adapter())`. Without that capability, scheduling can fail after
the append commits. Delivery can repeat. Make receivers idempotent.

Publishers include [`outbox/webhook`](outbox/webhook), [`outbox/kafka`](outbox/kafka), [`outbox/sns`](outbox/sns).
</details>

<details>
<summary><b>🔄 Event Versioning & Upcasting</b></summary>

```go
// Upcast v1 → v2 by adding a default Currency field.
type orderCreatedV1ToV2 struct{}

func (u orderCreatedV1ToV2) EventType() string { return "OrderCreated" }
func (u orderCreatedV1ToV2) FromVersion() int  { return 1 }
func (u orderCreatedV1ToV2) ToVersion() int    { return 2 }
func (u orderCreatedV1ToV2) Upcast(data []byte, m mink.Metadata) ([]byte, error) {
	var obj map[string]interface{}
	if err := json.Unmarshal(data, &obj); err != nil {
		return nil, err
	}
	if obj == nil {
		return nil, errors.New("expected an order object")
	}
	obj["currency"] = "USD"
	return json.Marshal(obj)
}

chain := mink.NewUpcasterChain()
if err := chain.Register(orderCreatedV1ToV2{}); err != nil {
	return err
}
store := mink.New(adapter, mink.WithUpcasters(chain))
// Old events are upcasted transparently on Load — the schema version lives in metadata.
```

See the [`versioning`](examples/versioning) example and the [Versioning guide](https://go-mink.dev/docs/advanced/versioning).
</details>

<details>
<summary><b>🔐 Field-Level Encryption & Crypto-Shredding</b></summary>

```go
provider, err := local.New(local.WithKey("dev", myKey)) // 32 bytes
if err != nil {
	return err
}
defer provider.Close()
encConfig := mink.NewFieldEncryptionConfig(
	mink.WithEncryptionProvider(provider),
	mink.WithDefaultKeyID("dev"),
	mink.WithEncryptedFields("CustomerCreated", "email", "phone", "ssn"),
)
store := mink.New(adapter, mink.WithFieldEncryption(encConfig))
```

Use a development key only for local testing. Revocation affects all events
sharing the key. Inventory those events and check the provider's recovery
window and any other key copies before treating data as unrecoverable.

Providers include [`encryption/local`](encryption/local), [`encryption/kms`](encryption/kms), [`encryption/vault`](encryption/vault). See the [Security guide](https://go-mink.dev/docs/advanced/security).
</details>

<details>
<summary><b>🧹 GDPR — Export, Erasure & Retention</b></summary>

The application identifies the subject, chooses the data to export and
authorizes erasure. Configure `NewDataEraser` with a subject resolver, a
shared-key guard and the affected stores. Inspect partial results and run
`Verify` against the intended scope. External copies need their own checks.

Preview a retention policy before authorizing any key changes.

```go
rm := mink.NewRetentionManager(store, []mink.RetentionPolicy{
	{Name: "shred-old-pii", Category: "user", MaxAge: 365 * 24 * time.Hour, Action: mink.ActionShred},
})
report, err := rm.DryRun(ctx)
// Check err, report.Errors and the proposed keys before considering Apply.
```

Explore [`export`](examples/export) & [`encryption`](examples/encryption), or read the [Security & GDPR guide](https://go-mink.dev/docs/security). The `mink gdpr` CLI can `discover`, `verify`, `erase`, and dry-run `retain`.
</details>

<details>
<summary><b>📝 Audit Logging</b></summary>

```go
auditStore := memory.NewAuditStore() // PostgreSQL store for production
bus.Use(mink.AuditMiddleware(mink.DefaultAuditConfig(auditStore)))

ctx = mink.WithActor(ctx, "alice@example.com")
result, err := bus.Dispatch(ctx, cmd)

entries, queryErr := auditStore.Find(ctx, mink.AuditQuery{CommandType: "WithdrawFunds"})
```

See the [`audit`](examples/audit) example and the [Audit Logging guide](https://go-mink.dev/docs/advanced/audit-logging).
</details>

<details>
<summary><b>📈 Observability — Prometheus & OpenTelemetry</b></summary>

```go
// Prometheus metrics
m := metrics.New(metrics.WithMetricsServiceName("order-service"))
bus.Use(m.CommandMiddleware())

// OpenTelemetry tracing
tracer := tracing.NewTracer(tracing.WithServiceName("order-service"))
bus.Use(tracing.CommandMiddleware(tracer))
```

See the [`metrics`](examples/metrics) & [`tracing`](examples/tracing) examples.
</details>

<details>
<summary><b>🧪 Testing utilities</b></summary>

```go
// BDD-style aggregate tests: Given → When → Then
order := NewOrder("order-123")
bdd.Given(t, order).
	When(func() error { return order.Create("customer-456") }).
	Then(OrderCreated{OrderID: "order-123", CustomerID: "customer-456"})

// Fluent event assertions
assertions.AssertEventTypes(t, events, "OrderCreated", "ItemAdded")

// Connect to an already running PostgreSQL instance.
container := containers.StartPostgres(t)
db := container.MustDB(ctx)
```

See the [`bdd-testing`](examples/bdd-testing) example and the [Testing guide](https://go-mink.dev/docs/guide/testing).
</details>

## Examples

Run `go run ./examples/<name>` for the programs or `go test ./examples/bdd-testing`
for the test suite. See [examples](examples/) for setup. The two examples
marked 🐘 need PostgreSQL.

| Example | Demonstrates | Infra |
|---------|--------------|:-----:|
| [basic](examples/basic) | Minimal event sourcing: events, aggregates, save/load | — |
| [cqrs](examples/cqrs) | Command bus + full middleware pipeline | — |
| [cqrs-postgres](examples/cqrs-postgres) | CQRS backed by PostgreSQL | 🐘 |
| [projections](examples/projections) | Inline & live read models, query builder | — |
| [feed-filter](examples/feed-filter) | Filter global events by stream, category or type | — |
| [sagas](examples/sagas) | Process manager with compensation | — |
| [versioning](examples/versioning) | Schema evolution via upcasting (v1→v2→v3) | — |
| [encryption](examples/encryption) | Field-level encryption + crypto-shredding | — |
| [reencrypt-inplace](examples/reencrypt-inplace) | Controlled rewrite of stored event data | — |
| [export](examples/export) | GDPR data export strategies | — |
| [audit](examples/audit) | Command audit-logging middleware | — |
| [metrics](examples/metrics) | Prometheus instrumentation | — |
| [tracing](examples/tracing) | OpenTelemetry distributed tracing | — |
| [msgpack](examples/msgpack) | MessagePack serialization | — |
| [protobuf](examples/protobuf) | Protobuf serialization | — |
| [bdd-testing](examples/bdd-testing) | Given/When/Then aggregate testing | — |
| [full-ecommerce](examples/full-ecommerce) | **Everything together** — a realistic system | 🐘 |

New here? Read [`basic`](examples/basic) → [`cqrs`](examples/cqrs) → [`projections`](examples/projections) → [`full-ecommerce`](examples/full-ecommerce).

## Performance

CI runs the shared adapter benchmarks on memory and PostgreSQL. Compare
like-for-like server, durability, pooling and workload settings. Report
throughput, latency percentiles and failed operations together.

```bash
make benchmark-adapters      # memory adapter (no infra)
make benchmark-adapters-pg   # PostgreSQL adapter (needs infra)
```

Details, latency percentiles, and a guide for benchmarking new adapters: [Benchmarks](https://go-mink.dev/docs/guide/benchmarks).

## Documentation

Full documentation lives at **[go-mink.dev](https://go-mink.dev)**.

| | |
|---|---|
| 🚀 **Get started** | [Introduction](https://go-mink.dev/docs/getting-started/introduction) · [Architecture](https://go-mink.dev/docs/getting-started/architecture) · [Tutorial](https://go-mink.dev/docs/tutorial/setup) |
| 🧠 **Core concepts** | [Event Store](https://go-mink.dev/docs/core/event-store) · [Read Models](https://go-mink.dev/docs/core/read-models) · [Adapters](https://go-mink.dev/docs/core/adapters) |
| 🔬 **Advanced** | [Advanced Patterns](https://go-mink.dev/docs/advanced/advanced-patterns) · [Versioning](https://go-mink.dev/docs/advanced/versioning) · [Security & GDPR](https://go-mink.dev/docs/advanced/security) · [Audit Logging](https://go-mink.dev/docs/advanced/audit-logging) · [API Design](https://go-mink.dev/docs/advanced/api-design) |
| 🛠️ **Guides** | [CLI](https://go-mink.dev/docs/guide/cli) · [Testing](https://go-mink.dev/docs/guide/testing) · [Benchmarks](https://go-mink.dev/docs/guide/benchmarks) |
| 📚 **Learn by reading** | [Blog Series](https://go-mink.dev/docs/blog-series/introduction) · [Architecture Decision Records](https://go-mink.dev/docs/adr/) · [Roadmap](https://go-mink.dev/docs/roadmap) |
| 🔎 **Reference** | [pkg.go.dev/go-mink.dev](https://pkg.go.dev/go-mink.dev) |

## Project Status

See [GitHub releases](https://github.com/AshkanYarmoradi/go-mink/releases)
for published tags and [the roadmap](website/docs/roadmap.md) for priorities.
Development targets `develop`. Release candidates come from `develop` and
stable releases from `main`. Check the version actually used by an application
with `go list -m go-mink.dev`.

## Contributing

Contributions are very welcome — whether it's a bug report, a docs fix, a new adapter, or a feature. 🙌

1. Read the [Contributing Guide](CONTRIBUTING.md) and [Code of Conduct](CODE_OF_CONDUCT.md).
2. Branch from `develop` (`feature/your-thing` or `fix/your-thing`).
3. Write tests for the changed behavior and run the checks below.
4. Open a PR against `develop` with a clear description.

```bash
make test-unit     # fast unit tests, no infrastructure needed
make test          # full suite (auto-starts PostgreSQL + Kafka via docker-compose)
make lint          # golangci-lint
make fmt           # go fmt ./...
```

**Great first contributions:** try an example, improve a doc page, add a benchmark, or implement an [`EventStoreAdapter`](adapters/adapter.go) for your favorite database. Browse [good first issues](https://github.com/AshkanYarmoradi/go-mink/labels/good%20first%20issue) to get started.

## Community & Support

- 💬 [**GitHub Discussions**](https://github.com/AshkanYarmoradi/go-mink/discussions) — questions, ideas, and show-and-tell
- 🐛 [**Issues**](https://github.com/AshkanYarmoradi/go-mink/issues) — bugs and feature requests
- 🔐 [**Security Policy**](.github/SECURITY.md) — report vulnerabilities privately
- ⭐ **Star the repo** if go-mink is useful to you — it genuinely helps others discover it.

## License

[Apache License 2.0](LICENSE) © go-mink contributors.

---

<p align="center"><b>go-mink</b> — Event Sourcing for Go, done right. 🦫</p>
