---
title: Architecture Decision Records
sidebar_position: 12
---

# Architecture Decision Records

These records explain the problems and alternatives considered when a design was proposed. Status records a decision at the time. For the shipped API and known gaps, check the [package map](/docs/getting-started/architecture), [adapter matrix](/docs/core/adapters) and [implementation review](/docs/advanced/architecture-review).

---

## What are ADRs?

Architecture Decision Records (ADRs) capture important architectural decisions made during the development of go-mink. Each ADR describes:

- **Context**: The situation and forces at play
- **Decision**: What we decided to do
- **Consequences**: The results of the decision (both positive and negative)

## ADR Index

| ID | Title | Status | Date |
|----|-------|--------|------|
| [ADR-001](event-sourcing-core) | Event Sourcing as Core Pattern | Accepted | 2024-01-15 |
| [ADR-002](postgresql-primary-storage) | PostgreSQL as Primary Storage | Accepted | 2024-01-15 |
| [ADR-003](cqrs-pattern) | CQRS Pattern Implementation | Accepted | 2024-02-01 |
| [ADR-004](command-bus-middleware) | Command Bus with Middleware Pipeline | Accepted | 2024-02-15 |
| [ADR-005](projection-types) | Three Projection Types | Accepted | 2024-03-01 |
| [ADR-006](optimistic-concurrency) | Optimistic Concurrency Control | Accepted | 2024-01-15 |
| [ADR-007](json-serialization) | JSON as Default Serialization | Accepted | 2024-01-15 |
| [ADR-008](testing-strategy) | BDD Testing Strategy | Accepted | 2024-04-01 |
| [ADR-009](error-handling) | Sentinel Errors with Typed Wrappers | Accepted | 2024-01-20 |
| [ADR-010](multi-tenancy) | Multi-tenancy via Metadata | Accepted | 2024-02-20 |
| [ADR-011](audit-logging-middleware) | Audit Logging Middleware | Accepted | 2026-06-04 |
| [ADR-012](012-case-insensitive-text-search.md) | Portable Case-Insensitive Text Search | Proposed | 2026-11-15 |
| [ADR-013](013-conditional-read-model-updates.md) | Atomic Conditional Updates for Read Models | Proposed | 2026-12-21 |

## ADR Template

When adding new ADRs, use this template:

```markdown
---
title: "ADR-XXX: Title"
sidebar_position: XXX
---

# ADR-XXX: Title

| Status | Date | Deciders |
|--------|------|----------|
| Proposed/Accepted/Deprecated/Superseded | YYYY-MM-DD | Team |

## Context

What is the issue that we're seeing that is motivating this decision?

## Decision

What is the change that we're proposing and/or doing?

## Consequences

### Positive
- Benefit 1
- Benefit 2

### Negative
- Drawback 1
- Drawback 2

### Neutral
- Side effect 1

## Alternatives Considered

### Alternative 1
Description and why it was rejected.

## References
- Link 1
- Link 2
```

## Status Definitions

| Status | Meaning |
|--------|---------|
| **Proposed** | Under discussion, not yet decided |
| **Accepted** | Decision has been made and implemented |
| **Deprecated** | No longer recommended, but still supported |
| **Superseded** | Replaced by another ADR |

## Contributing

When making significant architectural changes:

1. Create a new ADR with the next available number
2. Use the template above
3. Submit a PR with the ADR for review
4. Update the index table after acceptance
