---
title: "ADR-013: Atomic Conditional Updates for Read Models"
sidebar_position: 13
---

# ADR-013: Atomic Conditional Updates for Read Models

| Status | Date |
|--------|------|
| Proposed | 2026-12-21 |

## Context

Two projections can own different columns on one row. The callback-based
PostgreSQL `Update` reads a model and writes back every mapped non-key field.
Another writer can change the row between those steps. Checking a version in
the callback leaves the same race.

## Decision

Offer [`ConditionalUpdater`](../core/read-models.md#atomic-conditional-updates)
as a separate capability. Require a unique key, a conjunction of equality or
null checks, and explicit assignments. A slice of filters keeps sorting,
pagination and counts out of the write API.

PostgreSQL executes one parameterized `UPDATE` through the repository's database
or the caller's transaction. It uses `COALESCE(column, value)` for `SetIfNull`.
At [Read Committed](https://www.postgresql.org/docs/17/transaction-iso.html#XACT-READ-COMMITTED),
a waiting writer checks its conditions again after the other writer commits.
Memory checks and applies the patch under the same lock, preserving exact
integer values and checking the resulting ID before publishing the change.

## Adapter contract

Adapters can call `mink.PrepareConditionalUpdate[T]` with the key column,
guards and assignments to validate field aliases and values. Bind values as
parameters. Preserve all omitted fields. Report whether the row accepted the
update, including same-value writes. Preserve errors separately from a failed
guard. Leave row creation and transaction retries to the caller.

Run `readmodeltest.AssertUpdateIf(t, repo)` from `go-mink.dev/testing/readmodeltest`
against an empty repository of `readmodeltest.Order`. Durable adapters also need
real-engine tests with independent connections, competing and disjoint writers,
rollback, commit, constraint failures and extra columns.

Adapters that support [grouped conditions and bulk updates](../core/read-models.md#grouped-conditions-and-bulk-updates)
can use `mink.PreparePredicateUpdate[T]` to validate every branch before writing.
Run `readmodeltest.AssertPredicateUpdates(t, repo)` against a fresh store. Test
`InsertIfAbsent` with `readmodeltest.AssertInsertIfAbsent(t, repo, other)` using
two writers on the same empty store.

For computed updates, handle the normalized `mink.IntegerExpression`
operand explicitly or reject it before executing a write. Run
`readmodeltest.AssertComputedUpdates` on an empty repository. The
[counter](../guide/computed-writes.md) and [lease](../guide/queue-claims.md)
capabilities use separate interfaces so an adapter can advertise only the
guarantees it implements.

## Implementation and adapter checks

The bundled memory repository and both PostgreSQL repository forms
implement conditional updates. The four reusable suites above exercise
patches and insert-if-absent. They do not prove general query parity,
lease contention, composite upserts or transaction behavior. Add
independent-session tests for each guarantee the new backend advertises.

For a new engine, verify the difference between a guard match and a
changed value. A same-value write that matched the guard must still
succeed. MySQL reports changed rows by default, so an implementation
needs a reliable matched-row count. [MySQL 8.4 UPDATE](https://dev.mysql.com/doc/refman/8.4/en/update.html)

MongoDB can apply a guarded write atomically to one document. An adapter
offering `BulkUpdater` must also prove rollback across the complete
matching set. A plain multi-document update cannot provide that
guarantee. [MongoDB atomicity and transactions](https://www.mongodb.com/docs/manual/core/write-operations-atomicity/)

## Follow-on work

The PostgreSQL package now provides [relational queries](../guide/relational-queries.md),
[streaming reads](../guide/transactional-reads.md) and
[aggregate writes](../guide/aggregate-writes.md). Those operations remain
separate from the conditional update interface. Generalize them only with
a second implementation and shared tests for the same semantics.
