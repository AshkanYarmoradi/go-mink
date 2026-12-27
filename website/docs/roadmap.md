---
title: Development roadmap
---

# Development roadmap

Use [GitHub releases](https://github.com/AshkanYarmoradi/go-mink/releases) for
published versions. The priorities below are engineering recommendations from
the [architecture review](/docs/advanced/architecture-review). They carry no
release date or support commitment.

## Available today

- [Event storage](/docs/core/event-store) with optimistic concurrency, snapshots and optional feeds. The bundled stores are [PostgreSQL and memory](/docs/core/adapters).
- [Read models](/docs/core/read-models), guarded updates and backfills. PostgreSQL adds relational queries, computed upserts, claims, native statements and verified migration batches.
- [Command processing and workflows](/docs/advanced/advanced-patterns), versioning, audit, serializers, transport integrations and [data governance](/docs/security). Retention and erasure APIs already exist. Applications supply policy and verify coverage.
- [CLI tooling](/docs/guide/cli), [testing fixtures](/docs/guide/testing) and [benchmarks](/docs/guide/benchmarks).

## Priority areas for contributors

| Priority | Work | Evidence needed before claiming support |
|---|---|---|
| Data integrity | Maintain the composite-key, feed, cursor and numeric regressions | Run the [review tests](/docs/advanced/architecture-review) against every claimed capability |
| Workflow reliability | Verify deployments across worker upgrades and interrupted recovery | Failure injection before and after commit, stale worker tests and retry/replay tests |
| Adapter portability | Exercise optional methods and command dependencies with a separate backend | Minimal external implementation, shared contract tests, explicit unsupported operations |
| Additional databases | Assess MySQL and MongoDB independently using the [implementation guide](/docs/guide/implementing-an-adapter) | Real engine tests, support matrix, failure and recovery procedures |

## Contributing

Start with the smallest observable behavior and a failing regression test.
Follow [CONTRIBUTING.md](https://github.com/AshkanYarmoradi/go-mink/blob/develop/CONTRIBUTING.md).
Review [decision records](/docs/adr/) for rationale and record evidence when
the implementation or operating conditions change.
