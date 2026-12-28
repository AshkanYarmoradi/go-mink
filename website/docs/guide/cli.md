---
title: CLI
sidebar_position: 10
---

# Mink CLI Tool

The `mink` CLI provides essential tooling for development and operations with event-sourced applications.

---

## Installation

Install the CLI using Go:

```bash
go install go-mink.dev/cmd/mink@latest
```

Or build from source:

```bash
git clone https://github.com/AshkanYarmoradi/go-mink.git
cd go-mink
go build -o mink ./cmd/mink
```

Verify installation:

```bash
mink version
```

---

## Overview

```bash
$ mink --help

Mink - Event Sourcing toolkit for Go

Mink is an Event Sourcing and CQRS toolkit for Go applications.
It provides a complete solution for building event-driven systems.

Quick Start:

  mink init           Initialize a new project
  mink generate       Generate code scaffolding
  mink migrate up     Run database migrations
  mink diagnose       Check your setup

Usage:
  mink [command]

Available Commands:
  init        Initialize a new mink project
  generate    Generate code scaffolding
  db          Check PostgreSQL readiness, create a database or stream a dump
  migrate     Database migrations
  projection  Manage projections
  stream      Inspect and manage event streams
  events      Query the global event feed by type, stream, or category
  diagnose    Run diagnostic checks
  schema      Schema management
  gdpr        GDPR data-governance operations
  version     Show version information
  help        Help about any command

Flags:
      --no-color   Disable colored output
  -h, --help       Help for mink
```

---

## Commands

### `mink init`

Initialize a new mink project with configuration and directory structure.

```bash
# Interactive mode (default)
$ mink init

Welcome to Mink!

? Project name: minkshop
? Go module path: github.com/mycompany/minkshop
? Database driver:
  > postgres
    memory

Created mink.yaml
Created migrations directory

Next Steps:
  1. Set DATABASE_URL environment variable
  2. Run 'mink migrate up' to create schema
  3. Generate your first aggregate with 'mink generate aggregate'

# Non-interactive mode
$ mink init --name=myapp --module=github.com/me/myapp --driver=postgres --non-interactive

# Initialize in a subdirectory
$ mink init my-project
```

**Flags:**

| Flag | Description |
|------|-------------|
| `--name` | Project name |
| `--module` | Go module path (auto-detected from go.mod) |
| `--driver` | Database driver: `postgres` or `memory` |
| `--non-interactive` | Skip interactive prompts |

Initialization creates missing `.gitkeep` files under the selected project
directory and preserves existing entries, including links. A directory link
must resolve inside the project. This applies to absolute and relative links.

**Generated `mink.yaml`:**

```yaml
version: "1"
project:
  name: minkshop
  module: github.com/mycompany/minkshop

database:
  driver: postgres
  url: ${DATABASE_URL}
  schema: mink
  migrations_dir: migrations

event_store:
  table_name: events
  snapshot_table_name: snapshots
  outbox_table_name: mink_outbox

generation:
  aggregate_package: internal/domain
  event_package: internal/events
  projection_package: internal/projections
  command_package: internal/commands
```

---

### `mink generate`

Generate boilerplate code for aggregates, events, projections, and commands.

**Aliases:** `gen`, `g`

Every generator validates names and directory settings before creating files.
The configured output directory (`generation.aggregate_package` /
`event_package` / `projection_package` / `command_package`) must resolve inside the project
root (the directory holding `mink.yaml`, or the current directory without one), its last
path element must be a lowercase Go package name (`^[a-z][a-z0-9_]*$`) that is neither a Go
keyword (`type`, `func`, `package`, …) nor the blank identifier `_`, and aggregate /
event / command / projection names — plus every `--events` entry — must be Go identifiers
(`^[A-Za-z_][A-Za-z0-9_]*$`) after PascalCasing, so `order_item` and `item-added` are still
accepted. Errors name the offending `mink.yaml` key.

The containment check resolves symbolic links before judging the path, so a directory that
looks contained but reaches outside the project through a link (`internal/link/domain` where
`internal/link` points elsewhere) is rejected with `path "…" resolves outside "…"`, and a
dangling link or link loop on the path is rejected rather than followed. The configured
directory is cleaned (`filepath.Clean`) before it is checked and created. Writes
use a directory handle rooted in the project. Generators refuse to overwrite existing
files by default. With `--force`, a generated file replaces a regular file through a
temporary sibling. The command refuses symbolic links even with `--force` and leaves
other hard links to the old file untouched. A multi-file generator can leave earlier
files in place if a later file fails. On Unix a replacement source file is
created with mode `0644` filtered by the current umask. Check permissions
before sharing a generated tree with other build users.

#### Generate Aggregate

```bash
# Interactive mode
$ mink generate aggregate Order
? Events (comma-separated): Created,ItemAdded,Shipped

Created internal/domain/order.go
Created internal/events/order_events.go
Created internal/domain/order_test.go

# With flags
$ mink generate aggregate Order --events Created,ItemAdded,Shipped --non-interactive
```

**Generated aggregate code:**

```go
// internal/domain/order.go
package domain

import (
    "errors"
    "go-mink.dev"
)

type Order struct {
    mink.AggregateBase
    // Add your aggregate state here
}

func NewOrder(id string) *Order {
    agg := &Order{}
    agg.SetID(id)
    agg.SetType("Order")
    return agg
}

func (a *Order) ApplyEvent(event interface{}) error {
    switch e := event.(type) {
    case Created:
        return a.applyCreated(e)
    case *Created:
        return a.applyCreated(*e)
    case ItemAdded:
        return a.applyItemAdded(e)
    // ... other events
    default:
        return errors.New("unknown event type")
    }
}

func (a *Order) applyCreated(e Created) error {
    // TODO: Apply the event to aggregate state
    return nil
}

// ... other apply methods
```

#### Generate Event

```bash
$ mink generate event PaymentReceived --aggregate Order

Created internal/events/paymentreceived.go
```

**Flags:**

| Flag | Short | Description |
|------|-------|-------------|
| `--aggregate` | `-a` | Aggregate this event belongs to |
| `--non-interactive` | | Skip prompts |

#### Generate Projection

```bash
$ mink generate projection OrderSummary --events OrderCreated,ItemAdded,OrderShipped

Created internal/projections/ordersummary.go
Created internal/projections/ordersummary_test.go
```

**Generated projection:**

```go
// internal/projections/ordersummary.go
package projections

import (
    "context"
    "encoding/json"
    "go-mink.dev"
)

type OrderSummaryProjection struct {
    // Add dependencies here
}

func NewOrderSummaryProjection() *OrderSummaryProjection {
    return &OrderSummaryProjection{}
}

func (p *OrderSummaryProjection) Name() string {
    return "OrderSummary"
}

func (p *OrderSummaryProjection) HandledEvents() []string {
    return []string{
        "OrderCreated",
        "ItemAdded",
        "OrderShipped",
    }
}

func (p *OrderSummaryProjection) Apply(ctx context.Context, event mink.StoredEvent) error {
    switch event.Type {
    case "OrderCreated":
        return p.handleOrderCreated(ctx, event)
    case "ItemAdded":
        return p.handleItemAdded(ctx, event)
    case "OrderShipped":
        return p.handleOrderShipped(ctx, event)
    }
    return nil
}
```

#### Generate Command

```bash
$ mink generate command CreateOrder --aggregate Order

Created internal/commands/createorder.go
```

**Generated command:**

```go
// internal/commands/createorder.go
package commands

import (
    "context"
    "errors"
    "go-mink.dev"
)

type CreateOrder struct {
    OrderID string
    // Add command fields here
}

func (c CreateOrder) AggregateID() string {
    return c.OrderID
}

func (c CreateOrder) CommandType() string {
    return "CreateOrder"
}

func (c CreateOrder) Validate() error {
    if c.OrderID == "" {
        return errors.New("order_id is required")
    }
    return nil
}

type CreateOrderHandler struct {
    store *mink.EventStore
}

func NewCreateOrderHandler(store *mink.EventStore) *CreateOrderHandler {
    return &CreateOrderHandler{store: store}
}

func (h *CreateOrderHandler) Handle(ctx context.Context, cmd CreateOrder) error {
    // TODO: Implement command handling
    return nil
}
```

---

### `mink db`

These PostgreSQL commands work before the event store is initialized. They
use the database URL from `mink.yaml`, or `DATABASE_URL` outside a project.
The example assumes the project reads `DATABASE_URL` or has no configuration
file. Configure credentials with a PostgreSQL password file.

```bash
export DATABASE_URL=postgres://operator@localhost:5432/postgres
mink db ready --timeout 5s
mink db create orders

export DATABASE_URL=postgres://operator@localhost:5432/orders
mink db dump --schema-only --output orders-schema.sql
mink db dump --format custom --output orders.dump
```

| Command | Behavior | Default timeout |
| --- | --- | --- |
| `db ready` (alias `db pg_isready`) | Runs [pg_isready](https://www.postgresql.org/docs/17/app-pg-isready.html). Exit codes are 0 for accepting, 1 for rejecting, 2 for no response or timeout and 3 for a failed probe. | 3s |
| `db create NAME` | Runs [CREATE DATABASE](https://www.postgresql.org/docs/17/sql-createdatabase.html) on the configured maintenance database using the Go driver. The role needs permission to create databases. An existing name returns an error. | 30s |
| `db dump` | Runs [pg_dump](https://www.postgresql.org/docs/17/app-pgdump.html) for the configured database. The default includes schema and data as plain SQL. Use `--format custom` for a `pg_restore` archive. | 30m |

Use a positive `--timeout` on any command. Install a `pg_dump` version at
least as new as the server's major version. None of these commands invokes
`psql`.

Set `MINK_POSTGRES_BIN` to the absolute path of a trusted PostgreSQL client
directory, such as `C:\Program Files\PostgreSQL\17\bin` on Windows. The Go
API and CLI use only that directory when configured. Windows requires this
setting. On Unix the default directories are `/usr/bin`, `/usr/local/bin`
and `/opt/homebrew/bin`. The tools receive database credentials, so the
adapter ignores the shell's search path.

For `ready` and `dump`, supply a single-host `postgres://` or `postgresql://`
URL with a database name. Supported query parameters are `sslmode`,
`sslrootcert`, `sslcert`, `sslkey`, `connect_timeout`, `application_name`,
`channel_binding`, `target_session_attrs` and `options`. The client tools
receive connection settings separately from their command arguments. A
password in the URL uses a temporary [password file](https://www.postgresql.org/docs/17/libpq-pgpass.html).
Without a URL password, the tools can use `PGPASSFILE` or the default password file.

Choose a **new file** with `--output` or `-o`. The CLI writes to a private
temporary file in the same directory, then publishes the completed backup
with a hard link. Existing files are preserved. Use a directory with restricted
access on Windows. On filesystems without hard links, use `--output -` to
stream to stdout. Check the exit code before using streamed data, since a
failed command can leave a partial stream.

For a schema-only archive without grants, comments, security labels,
publications or subscriptions, select the exclusions explicitly. Before
restoring, verify the host, role and existing empty destination database.
`pg_restore` uses its own connection settings. Keep the password in the
libpq password file.

```bash
mink db dump --schema-only --format custom --output structure.dump \
  --no-owner --no-privileges --no-comments --no-security-labels \
  --no-publications --no-subscriptions
pg_restore --list structure.dump
pg_restore --no-owner --exit-on-error \
  --dbname 'postgresql://operator@localhost:5432/empty_database' structure.dump
```

PostgreSQL honors `pg_dump --no-owner` for plain SQL. Custom archives still
contain source owner names. Use [pg_restore --no-owner](https://www.postgresql.org/docs/17/app-pgrestore.html)
to create objects under the restoring role. Review definitions before sharing
the archive or restoring it into a trusted environment.

#### Go API

Use the `go-mink.dev/adapters/postgres` package with a caller-owned maintenance
pool and a URL for the new database. The probe checks server status. Use
`postgres.CheckReady(ctx, db)` for a query that requires a working login.

```go
func provision(ctx context.Context, maintenance *sql.DB, targetURL string, out io.Writer) error {
    if err := postgres.ServerReady(ctx, targetURL); err != nil {
        return err
    }
    if err := postgres.CreateDatabase(ctx, maintenance, "orders"); err != nil {
        return err
    }
    return postgres.DumpDatabase(ctx, targetURL, out, postgres.DumpOptions{
        CustomFormat: true,
    })
}
```

`CreateDatabase` runs outside a transaction and preserves PostgreSQL errors,
including SQLSTATE `42P04` for a duplicate name. A later dump failure leaves
the database in place. The dump uses its own connection and leaves the writer
open. Discard its output on error. Use `errors.Is` with
`postgres.ErrServerRejecting` or `postgres.ErrServerNoResponse` for probe
failures, and `errors.As` with `*exec.ExitError` for tool exit codes.

`postgres.DumpDatabaseWithExclusions` accepts the same arguments as
`DumpDatabase` plus a `postgres.DumpExclusions` value. Each true field
selects the corresponding CLI exclusion. For example, set `Privileges` and
`Comments` to omit both grants and comments.

For a disposable database only, use
`postgres.DropDatabase(ctx, maintenance, name, postgres.DropDatabaseOptions{IfExists: true, Force: true})`.
Confirm the server and target first. The pool must connect to a different
database. This standalone operation cannot be rolled back. The adapter rejects
blank names, `postgres`, `template0` and `template1`. PostgreSQL 13+ supports
[forced disconnection](https://www.postgresql.org/docs/17/sql-dropdatabase.html).
Prepared transactions, replication resources or insufficient permissions can
still prevent the drop. `IfExists` suppresses only a missing database.

PostgreSQL drops whichever database has that name when the command runs.
Use a fresh, unique name for every disposable database. Keep exclusive
control of the name from creation through removal. After an interrupted
attempt, check the target again before retrying. Do not retry if another
process could have reused the name.

#### Consistent table copies

These PostgreSQL-only Go operations run on a caller-owned transaction.
Select repeatable read or serializable isolation so every source table uses
the same snapshot. Start a fresh transaction and call `CreateTableSnapshot`
before any query that establishes a snapshot. Setting local timeouts first
is safe. The copy acquires an `ACCESS SHARE` lock on every source before
taking the snapshot, so concurrent truncation or a table rewrite must wait
or finish first. Locks last until the transaction ends. Use a new
destination schema for each copy.

```go
func copyTables(ctx context.Context, db *sql.DB, destination string) error {
    tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
    if err != nil {
        return err
    }
    defer tx.Rollback()
    limits := postgres.LocalTimeouts{Lock: 5 * time.Second, Statement: time.Minute}
    if err := postgres.SetLocalTimeouts(ctx, tx, limits); err != nil {
        return err
    }
    err = postgres.CreateTableSnapshot(ctx, tx, postgres.TableSnapshot{
        SourceSchema: "sales", DestinationSchema: destination,
        ManifestTable: "manifest", TimestampColumn: "captured_at",
        Tables: []postgres.SnapshotTable{
            {Name: "orders", CountColumn: "order_rows"},
            {Name: "items", CountColumn: "item_rows"},
        },
    })
    if err != nil {
        return err
    }
    return tx.Commit()
}
```

Each limit is an exact whole number of milliseconds from 1 through 2147483647.
Zero preserves the current setting. The [timeouts](https://www.postgresql.org/docs/17/runtime-config-client.html)
apply per statement or lock attempt until the transaction ends. Bound the
entire transaction separately with the context. Invalid limits, names,
duplicate columns and insufficient isolation return `mink.ErrInvalidQuery`.
Database failures retain their driver cause, including SQLSTATE `42P06`
when the destination already exists. Roll back on any failure.

The adapter qualifies each table with its physical schema and copies visible
rows and column types using `CREATE TABLE AS`. PostgreSQL takes ordinary read
locks on the sources. The copy omits indexes, constraints, defaults and grants.
The single-row manifest records the transaction start time as `timestamptz`
and one `bigint` count per copied table in the declared order.

---

### `mink migrate`

Database schema migration management.

#### Create Migration

```bash
$ mink migrate create add_customer_index

Created migrations/003_20260107120000_add_customer_index.sql
Created migrations/003_20260107120000_add_customer_index.down.sql
```

Supply a single filename stem. The CLI lowercases it and converts spaces and
hyphens to underscores. Use ASCII letters, digits, underscores and single dots.
Paths, repeated dots, a trailing dot and the reserved suffix `.down` are rejected.
Both files must be new entries in the configured migrations directory within
the project.

**With SQL content:**

```bash
$ mink migrate create add_index --sql "CREATE INDEX idx_customer ON orders(customer_id);"
```

#### Run Migrations

```bash
$ mink migrate up

Running migrations...

Applying migrations:
  20260107100000_initial_schema.sql
  20260107110000_add_projections.sql

All migrations applied successfully.

# Apply specific number of migrations
$ mink migrate up --steps 1

# Commit each PostgreSQL file and its history record together
$ mink migrate up --atomic
```

#### Rollback Migrations

Rolling back executes `.down.sql` files, which is destructive, so the command lists the
migrations it is about to revert and asks for confirmation (default **No**) before any SQL
runs. Pass `--yes` / `-y` (or `--non-interactive`) when scripting; without a terminal and
without either flag the command fails instead of rolling back.

```bash
$ mink migrate down

? Roll back 1 migration(s)?
  This executes the down migration(s) for:
    20260107110000_add_projections.sql
  The SQL is destructive and is not undone automatically.   › Yes / No

Rolling back 1 migration(s)...
  Rolled back 20260107110000_add_projections.sql

# Rollback multiple, skipping the prompt
$ mink migrate down --steps 2 --yes
```

**Flags:**

| Flag | Short | Description |
|------|-------|-------------|
| `--steps` | `-n` | Number of migrations to roll back (default 1) |
| `--atomic` | | Commit each down script and removal of its history record together |
| `--yes` | `-y` | Skip the rollback confirmation prompt |
| `--non-interactive` | | Skip interactive elements, including the confirmation |

#### Atomic PostgreSQL migrations

Use explicit SQL to rename a read model column or change its type. For example,
suppose `projections.orders.qty` is an `integer`. Run `mink migrate create widen_quantity`
and edit both generated files. In the up file (`.sql`), rename the column and widen it.

```sql
ALTER TABLE projections.orders RENAME COLUMN qty TO quantity;
ALTER TABLE projections.orders
  ALTER COLUMN quantity TYPE bigint USING quantity::bigint;
```

In the matching `.down.sql` file, restore the original type and name.

```sql
ALTER TABLE projections.orders
  ALTER COLUMN quantity TYPE integer USING quantity::integer;
ALTER TABLE projections.orders RENAME COLUMN quantity TO qty;
```

Check that this migration is next in order before applying it. Coordinate the rename
with readers and writers that use the old column name.

```bash
mink migrate status
mink migrate up --atomic --steps 1

# To undo the latest migration, review and confirm the rollback
mink migrate down --atomic --steps 1
```

`--atomic` runs each file and its history change in one PostgreSQL transaction.
By default the CLI executes SQL and updates history separately. In atomic mode,
the runner locks the history table and checks that the file is still pending
on the way up or still the latest applied migration on the way down. A missing
down file stops the rollback. Empty scripts and comment-only templates are
rejected in both directions.

If a statement fails, PostgreSQL rolls back that file and its history change.
The CLI stops and earlier files stay committed. For example, a quantity outside
the `integer` range prevents the down migration from completing. The column
remains `quantity bigint` and the migration stays applied. Check `mink migrate status`,
resolve the data issue, then retry.

Use trusted SQL files and leave transaction control to the adapter. Atomic
mode uses PostgreSQL's `plpgsql` language to execute the file inside the
transaction. The server rejects transaction commands such as `BEGIN`,
`COMMIT` and `ROLLBACK` in the script. Run statements that
require execution outside a transaction, such as `CREATE INDEX CONCURRENTLY`,
separately.

:::note Security note
Migration names are read back from the migrations table and must match
`[A-Za-z0-9_.-]+` with no `..`; the resolved `.sql` / `.down.sql` path must stay inside
`database.migrations_dir` — symbolic links are resolved before that containment check, so
a link inside the migrations directory cannot redirect a migration file outside it, and a
dangling link on the path is rejected. One bad row fails the whole read, and `migrate up` / `migrate
down` / `migrate status` fail with `failed to read applied migrations: …` when the table
cannot be read, rather than treating every migration as pending and re-running it.
:::

#### Check Status

```bash
$ mink migrate status

Migration Status

┌────────────────────────────────────────┬─────────┬─────────────────────┐
│ Migration                              │ Status  │ Applied At          │
├────────────────────────────────────────┼─────────┼─────────────────────┤
│ 20260107100000_initial_schema.sql      │ Applied │ 2026-01-07 10:00:00 │
│ 20260107110000_add_projections.sql     │ Applied │ 2026-01-07 11:00:00 │
│ 20260107120000_add_customer_index.sql  │ Pending │ -                   │
└────────────────────────────────────────┴─────────┴─────────────────────┘

2 applied, 1 pending
```

---

### `mink projection`

Manage event projections.

**Aliases:** `proj`

#### List Projections

Listing is read-only. For older PostgreSQL stores, complete the
[checkpoint upgrade](../core/event-store.md#upgrading-projection-checkpoints)
before inspecting projections.

```bash
$ mink projection list

Projections

┌──────────────────┬──────────┬───────────┬─────────────────────┐
│ Name             │ Position │ Status    │ Last Updated        │
├──────────────────┼──────────┼───────────┼─────────────────────┤
│ OrderSummary     │ 15,234   │ Active    │ 2026-01-07 09:30:00 │
│ CustomerStats    │ 14,890   │ Paused    │ 2026-01-06 16:45:00 │
└──────────────────┴──────────┴───────────┴─────────────────────┘
```

#### View Projection Status

```bash
$ mink projection status OrderSummary

Projection: OrderSummary

  Name:        OrderSummary
  Position:    15,234 / 15,246
  Status:      Active
  Last Update: 2026-01-07T09:30:00Z

  Progress:
  [████████████████████████████████████████] 99.9%
```

#### Rebuild Projection

Stop the relevant workers before resetting a checkpoint. This command resets
stored progress. The application must run the projection again and decide how
to clear or reconcile existing rows. The CLI has no access to the application's
projection handlers.

```bash
$ mink projection rebuild OrderSummary

? Rebuild projection 'OrderSummary'? This will reset the checkpoint and replay all events.
> Yes

Rebuilding projection 'OrderSummary'...

Checkpoint reset to 0
Projection will rebuild on next run

# Skip confirmation
$ mink projection rebuild OrderSummary --yes
```

#### Pause/Resume Projections

On PostgreSQL these commands change the status on an existing checkpoint row.
Async workers using the PostgreSQL adapter as their checkpoint store check
the status before each batch. Wait for all instances to report a pause and
let in-flight work finish before maintenance. A successful CLI call confirms
the status write only. Live workers, older engines through v1.1.39 and stores
without `mink.ProjectionPauseReader` require separate coordination.

```bash
# Pause
$ mink projection pause CustomerStats
Paused projection 'CustomerStats'

# Resume
$ mink projection resume CustomerStats
Resumed projection 'CustomerStats'
```

---

### `mink stream`

Inspect and manage event streams.

#### List Streams

```bash
$ mink stream list

Event Streams

┌────────────────┬─────────┬───────────────┬─────────────────────┐
│ Stream ID      │ Events  │ Last Event    │ Updated             │
├────────────────┼─────────┼───────────────┼─────────────────────┤
│ Order-abc123   │ 15      │ OrderShipped  │ 2026-01-07 09:30:00 │
│ Order-def456   │ 8       │ ItemAdded     │ 2026-01-06 16:45:00 │
│ Cart-xyz789    │ 3       │ ItemRemoved   │ 2026-01-07 08:15:00 │
└────────────────┴─────────┴───────────────┴─────────────────────┘

# Filter by prefix
$ mink stream list --prefix Order-

# Limit results
$ mink stream list --limit 10
```

#### View Stream Events

```bash
$ mink stream events Order-abc123

Events in Order-abc123

┌─────┬────────────────┬─────────────────────┬──────────────────────────┐
│ Ver │ Type           │ Timestamp           │ Data                     │
├─────┼────────────────┼─────────────────────┼──────────────────────────┤
│ 1   │ OrderCreated   │ 2026-01-05 10:00:00 │ {"customerId":"cust-1"}  │
│ 2   │ ItemAdded      │ 2026-01-05 10:01:00 │ {"sku":"WIDGET-01"}      │
│ 3   │ ItemAdded      │ 2026-01-05 10:02:00 │ {"sku":"GADGET-02"}      │
└─────┴────────────────┴─────────────────────┴──────────────────────────┘

# Limit events
$ mink stream events Order-abc123 --max-events 10

# Start from version
$ mink stream events Order-abc123 --from 5
```

#### Export Stream

```bash
$ mink stream export Order-abc123 --output order_backup.json

Exported 15 events to order_backup.json
```

Without `--output`, exports create a new file in the working directory. Simple
IDs such as `Order-abc123` produce `Order-abc123.json`. Long IDs and IDs
containing path separators or other unsupported characters produce
`stream~<SHA-256 of the ID>.json`. The default refuses existing files and
requires a filesystem that supports hard links. Supply `--output` to choose
a path or replace an existing file.

Exports contain event payloads and preserve field-encrypted data as stored.
Both modes write a private temporary file beside the destination, with mode
`0600` on POSIX and directory ACLs on Windows. Explicit output replaces
the destination entry by renaming the completed file. Existing links at
the output filename are replaced without modifying their targets.

#### Stream Statistics

```bash
$ mink stream stats

Event Store Statistics

Total Streams:     12,456
Total Events:      1,234,567
Events Today:      5,432
Average Events/Stream: 99

Top Event Types:
  OrderCreated:    45,234 (12.3%)
  ItemAdded:       123,456 (33.5%)
  OrderShipped:    34,567 (9.4%)
```

---

### `mink events`

Query the **global** event feed by indexed axis — event type, stream id, or stream
category — starting after a global position. Where `mink stream events` walks a *single*
stream by version, `mink events` scans *across all* streams by global position.

This is an **introspection / ops / migration** tool over the raw log (audit browsers,
backfill scanners, diagnostics) — not an application read path. For unindexed criteria (a
tenant in metadata, a payload field) or application queries, project a read model instead.

```bash
# Every OrderPlaced across all streams, from the start
$ mink events --type OrderPlaced

Event Feed

┌──────────┬──────────────┬───────────────┬─────────────────────┐
│ Position │ Stream       │ Type          │ Time                │
├──────────┼──────────────┼───────────────┼─────────────────────┤
│ 42       │ Order-abc123 │ OrderPlaced   │ 2026-01-05 10:00:00 │
│ 87       │ Order-def456 │ OrderPlaced   │ 2026-01-06 16:45:00 │
└──────────┴──────────────┴───────────────┴─────────────────────┘

Showing 2 event(s)

# Either type — repeatable or comma-separated (an OR set)
$ mink events --type OrderPlaced --type OrderShipped
$ mink events --type OrderPlaced,OrderShipped

# Exact stream set
$ mink events --stream Order-abc123 --stream Order-def456

# A whole category (Order-*), after position 1000, capped at 100
$ mink events --category Order --from 1000 --limit 100

# Machine-readable output for scripts / CSV pipelines (jq-friendly)
$ mink events --type OrderPlaced --json
```

**Flags**

| Flag | Short | Description |
| --- | --- | --- |
| `--type` | `-t` | Event type(s); repeatable or comma-separated (`event_type IN …`) |
| `--stream` | `-s` | Exact stream id(s); repeatable or comma-separated (`stream_id IN …`) |
| `--category` | `-c` | Stream category (`stream_id LIKE '<category>-%'`) |
| `--from` | `-f` | Start **after** this global position (exclusive; default `0`) |
| `--limit` | `-n` | Maximum events to return (default `50`; `0` = adapter cap) |
| `--json` |  | Emit a JSON array instead of a table |

Axes **AND**-compose; a multi-valued axis is an **OR** set; an empty filter walks the whole
feed (like an unfiltered load-from-position). Results are ordered by ascending global
position, exclusive of `--from`, and bounded by `--limit`.

:::note Indexed-only by design
The filter covers only columns the event store indexes (`event_type`, `stream_id` /
category). There is deliberately **no** metadata/tenant or payload axis — those belong in a
read-model projection, keeping this a bounded introspection primitive rather than an ad-hoc
query engine over the event log. Field-encrypted `data` is shown as stored (the CLI holds no
keys), so use `--json` and decrypt downstream if needed.
:::

---

### `mink diagnose`

Run diagnostic checks on your mink setup.

**Aliases:** `diag`, `doctor`

```bash
$ mink diagnose

Mink

Running Diagnostics

  Checking Go Version... OK
    go1.27.5
  Checking Configuration... OK
    Project: minkshop, Driver: postgres
  Checking Database Connection... OK
    Connected to PostgreSQL 16.1
  Checking Event Store Schema... OK
    All tables present (events, streams, snapshots, checkpoints)
  Checking Projections... OK
    2 projections healthy
  Checking System Resources... OK
    Memory: 45.2 MB used, 128.0 MB total

──────────────────────────────────────────────────────

All checks passed! Your mink setup is healthy.
```

**When issues are detected:**

```bash
$ mink diagnose

  Checking Database Connection... WARNING
    DATABASE_URL not set

Recommendations:
  -> Set DATABASE_URL environment variable
```

---

### `mink schema`

Generation runs offline using the configured driver. PostgreSQL produces DDL,
memory produces an informational message, and unsupported drivers fail.
Run `mink schema validate` separately to check connectivity and installed
tables. Check the target schema and table names before applying it. Event-store initialization uses `events` and
`snapshots` even if the CLI has custom output names.

#### Generate Schema

PostgreSQL output includes the same [checkpoint upgrade](../core/event-store.md#upgrading-projection-checkpoints)
as store initialization. Apply the script with the migration role and keep
the `DO` block intact. Generation writes SQL only. Table existence checks
in `mink schema validate` cannot confirm the pause column is ready.

```bash
# Output to file
$ mink schema generate --output schema.sql

Generated schema to schema.sql

# Output to stdout
$ mink schema print
```

**Generated schema:**

```sql
-- Mink Event Store Schema (PostgreSQL)
-- Generated for: minkshop

CREATE SCHEMA IF NOT EXISTS "mink";

-- Includes streams, events, snapshots, checkpoints, migrations,
-- outbox, and idempotency tables using schema-qualified names.
```

---

### `mink gdpr`

Subject-centric **GDPR data-governance** operations over the event store. These verbs are
**read-only**: the CLI operates through the diagnostic adapter and deliberately does **not**
hold your application's encryption keys, so it produces auditable *plans and reports* —
actual key revocation runs from your application via `mink.NewDataEraser(...).Erase` and
`mink.NewRetentionManager(...).Apply`. See [GDPR & Data Governance](/docs/security).

Requires a `mink.yaml` (it uses the configured store — `postgres` or `memory`).

#### Discover a subject's footprint

Resolve every stream and event tagged for a data subject, plus the distinct encryption
keys protecting them. This is the read-only erasure preview.

```bash
$ mink gdpr discover user-123

🗄️  Subject footprint: user-123

  Streams:         2
  Tagged events:   7
  Encryption keys: 1

┌────────────────┬───────────────┐
│ Stream         │ Tagged events │
├────────────────┼───────────────┤
│ Order-o1       │ 3             │
│ User-user-123  │ 4             │
└────────────────┴───────────────┘

🔑 Encryption keys
  • tenant-A
```

If tagging was not applied uniformly (legacy untagged events exist), the footprint is
reported as **PARTIAL** — treat it as incomplete. The CLI holds no `SubjectTagger`, so it
attributes by persisted `$subjects` tags only; untagged events that your application's
tagger *could* attribute (see the
[attribution rule](/docs/security#subject-discovery)) are counted and erased by the
in-app `SubjectResolver` / `DataEraser`, not here.

#### Verify erasure readiness

Classify a subject's tagged events by encryption posture: encrypted (crypto-shreddable)
vs. **residual cleartext** (written before encryption was enabled — must be handled on the
read side).

```bash
$ mink gdpr verify user-123

🔒 Erasure readiness: user-123

  Tagged events:          7
  Encrypted (shreddable): 7
  Cleartext (residual):   0
  Encryption keys:        1

✓ All tagged events are encrypted — the subject is fully crypto-shreddable
```

#### Print an erasure plan

Resolve the footprint and list the encryption keys that must be revoked. The CLI does not
revoke them (it holds no keys) — run the erasure from your app or your KMS/Vault console.

```bash
$ mink gdpr erase user-123

🗄️  Subject footprint: user-123
  ...

🔑 Erasure plan — revoke these keys
  → tenant-A

ℹ Execute via mink.NewDataEraser(store, ...).Erase — the CLI does not hold your keys
```

#### Preview a retention policy (dry-run)

Report how many events a retention policy would crypto-shred, without changing anything.

```bash
$ mink gdpr retain --category Customer --max-age 8760h

📊 Retention preview (dry-run)

  Scanned:  1240 events
  Matched:  38 events
  Unencrypted matches: 2 (plaintext — cannot be crypto-shredded)
  Keys to revoke:      1 [key-customer-2025]
  Shared keys skipped: 1 [key-default]
  Keys revoked:        0 (dry-run: nothing is revoked)
  Errors:              2

⚠ 38 event(s) would be crypto-shredded — run RetentionManager.Apply with your encryption provider to enforce
⚠ 1 key(s) refused by the shared-key guard — they also protect events outside this policy and will NOT be revoked (use per-scope keys, or WithAllowSharedKeyRevocation to accept the blast radius)
⚠ 2 matched event(s) carry no encryption envelope and would remain in plaintext — remediate via a RedactFields/Anonymize policy

⚠ Errors
  • mink: retention refused to revoke an encryption key: it also protects 57 event(s) outside the Shred policy scope (blast-radius guard); use a per-scope key or WithAllowSharedKeyRevocation
  • mink: retention shred matched events with no field-encryption envelope; they remain in plaintext
```

The preview shows the blast radius the shred guard computed: `Keys to revoke` are keys used only by matched events, `Shared keys skipped` are keys that also protect events outside the policy (skipped by default; see `WithAllowSharedKeyRevocation` in the Go API), and `Unencrypted matches` are matched events that carry no complete encryption envelope (`mink.HasEncryptionEnvelope`) and therefore cannot be crypto-shredded. `Errors` lists one entry per refused key plus one for matched plaintext, so `report.Failed()` is true in the Go API whenever either is non-zero. Only key ids and counts are printed, never event payloads — and stored values (key ids, stream ids, subject ids, error text) are rendered with control characters replaced by `U+FFFD`, so a poisoned key id cannot forge or hide a report line. The `Keys to revoke` / `Shared keys skipped` lines *do* print key ids (an operator needs them to split keys); under per-subject keys they embed subject ids, so treat the output as sensitive. The `Errors` entries print counts only — a `RetentionSharedKeyError` message never names the key it refused.

**Flags for `retain`** (at least one matcher is required):

| Flag | Description |
|------|-------------|
| `--prefix` | Match stream-id prefix |
| `--category` | Match stream category (text before the first `-`) |
| `--tenant` | Match metadata tenant id |
| `--event-type` | Match event type |
| `--max-age` | Match events older than this age (e.g. `8760h`) |

---

### `mink version`

Display version information with a beautiful animated display.

```bash
$ mink version

Mink

┌───────────┬─────────────────────────────┐
│ Version   │ v1.0.0                      │
│ Commit    │ abc123def                   │
│ Built     │ 2026-01-07                  │
│ Go        │ go1.27.5                    │
│ OS/Arch   │ darwin/arm64                │
└───────────┴─────────────────────────────┘
```

---

## Configuration

### Configuration File

The CLI looks for `mink.yaml` in the current directory or parent directories, stopping at
the nearest directory that contains a `go.mod` file: a directory holding `go.mod` is still
searched, but nothing above the Go module boundary is, so a `mink.yaml` planted in a shared
parent directory can never take over your database URL, migrations directory or
code-generation output paths (without any `go.mod` on the path the search continues to the
filesystem root; a *directory* named `go.mod` is not a module file and is walked past, as
the `go` tool does). The search fails closed: only "does not exist" counts as `mink.yaml` or
`go.mod` being absent, and any other error while looking — permission denied on a directory
in the chain, an I/O error — aborts the search with `config search aborted: …` (every command surfaces that error;
the ones that fall back to built-in defaults do so only when no `mink.yaml` exists, never
when the search was aborted, and a genuinely missing file still reads `no mink.yaml
found: …`) rather than being treated as "no `go.mod` here", which would let an ancestor
`mink.yaml` take over. The file can contain a literal database URL, so `mink init` writes it
with mode `0600` (`config.ConfigFileMode`) through `config.WriteSecureFile` (as does
`config.SaveFile`), which replaces the file atomically: the content is written and synced to
a fresh `0600` temporary file next to it (`.mink.yaml.<random>.tmp`) that is then renamed
over `mink.yaml`. An existing, more permissive `mink.yaml` therefore ends up `0600` with the
new content, a symlink or hard link at that path is replaced rather than followed, and on
failure the temporary file is removed and the old `mink.yaml` is left untouched; the write
needs write permission on the directory, not only on the file.

```yaml
version: "1"

project:
  name: minkshop
  module: github.com/mycompany/minkshop

database:
  driver: postgres           # postgres or memory
  url: ${DATABASE_URL}       # Expanded from the environment — allow-listed names only, see below
  schema: mink
  migrations_dir: migrations

event_store:
  table_name: events
  snapshot_table_name: snapshots
  outbox_table_name: mink_outbox

generation:
  aggregate_package: internal/domain
  event_package: internal/events
  projection_package: internal/projections
  command_package: internal/commands
```

### Environment Variables

| Variable | Description |
|----------|-------------|
| `DATABASE_URL` | PostgreSQL connection string (the default `database.url` reference) |
| `MINK_CONFIG_ENV_ALLOW` | Comma-separated extra variable-name *prefixes* that `mink.yaml` may reference (see below) |

**Set the complete connection string in the environment.** Use
`url: "${DATABASE_URL}"` in `mink.yaml`. The CLI accepts a single `${NAME}`
or `$NAME` reference as the entire field. The name must start with `MINK_`,
`DATABASE_`, `DB_`, `PG` or `POSTGRES` and end in `_URL` or `_DSN`
(case-insensitive). For example, `${DB_MAINTENANCE_URL}` is valid.
`MINK_CONFIG_ENV_ALLOW=CUSTOM_,OTHER_` adds prefixes with the same suffix
requirement. Expose only connections the current project may use.

Include the host, database and TLS options in that environment variable.
The CLI rejects embedded substitutions, appended parameters and credentials
such as `$PGPASSWORD` in the YAML field. PostgreSQL clients may inherit
credentials even for a literal URL, so an existing literal in `mink.yaml`
must match the operator's `DATABASE_URL` exactly.

**Example DATABASE_URL:**
```bash
export DATABASE_URL="postgres://user:password@db.internal:5432/mydb?sslmode=verify-full&sslrootcert=/etc/ssl/certs/postgres-ca.crt"   # sslmode=disable is acceptable only against a local development database
```

---

## Testing

The CLI tool has comprehensive test coverage (84.9%):

| Category | Tests | Description |
|----------|-------|-------------|
| Unit Tests | ~200 | Core logic, helpers, validation |
| Integration Tests | 67 | PostgreSQL operations |
| E2E Tests | 4 | Complete workflows |

### Running Tests

```bash
# Unit tests only
go test -short ./cli/...

# All tests (requires PostgreSQL)
docker-compose -f docker-compose.test.yml up -d
go test ./cli/...

# With coverage
go test -cover ./cli/...
```

---

## Tips & Best Practices

### Use Non-Interactive Mode for CI/CD

```bash
mink init --name=myapp --driver=postgres --non-interactive
mink generate aggregate Order --events Created,Shipped --non-interactive
mink migrate up
```

### Generate with Go Generate

Add to your Go files:

```go
//go:generate mink generate aggregate Order --events Created,Shipped --non-interactive
//go:generate mink generate projection OrderSummary --events Created,Shipped --non-interactive

package domain
```

Then run:

```bash
go generate ./...
```

---

## Troubleshooting

### "DATABASE_URL not set"

```bash
export DATABASE_URL="postgres://user:pass@localhost:5432/mydb?sslmode=disable"   # local development only; use sslmode=verify-full against any real server
```

### "mink.yaml not found"

Run `mink init` to create the configuration file, or check you're in the correct directory.
Remember that the upward search stops at the nearest `go.mod`: a `mink.yaml` above your Go
module is deliberately ignored — move it into the module (typically next to `go.mod`); there
is no config-path flag or environment variable that overrides the search.

### "which the CLI will not expand"

Move the complete connection URL to `DATABASE_URL` and set
`database.url` to `"${DATABASE_URL}"`. For a custom variable such as
`SERVICE_DSN`, add `SERVICE_` to `MINK_CONFIG_ENV_ALLOW`.

### "Permission denied" on migrations

Ensure your database user has CREATE TABLE permissions:

```sql
GRANT ALL PRIVILEGES ON DATABASE mydb TO myuser;
GRANT ALL PRIVILEGES ON SCHEMA mink TO myuser;
```

---

Next: [Roadmap →](/docs/roadmap)
