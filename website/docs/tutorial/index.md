---
title: "Tutorial: Building an E-Commerce App"
sidebar_position: 13
---

# Tutorial: Building an E-Commerce App with go-mink

MinkShop is a teaching project. Model products, carts and orders, route
commands to handlers, and build product listings, order history and a
dashboard. Work through the chapters in order. Later sections include
integration excerpts that need your own service wiring.

A product command records a stock change as an event. Replaying a product's
stream reconstructs its current quantity. To show many products in one query,
the application delivers those events to a projection that maintains a catalog.
A write can succeed before the catalog catches up. The testing chapter checks
the aggregate and view separately.

## Tutorial Parts

| Part | Title | Duration | What You'll Learn |
|:-----|:------|:---------|:------------------|
| 1 | [Project Setup](/docs/tutorial/setup) | 20 min | Install go-mink, configure PostgreSQL, project structure |
| 2 | [Domain Modeling](/docs/tutorial/domain-modeling) | 45 min | Define events, build aggregates, implement business rules |
| 3 | [Commands & CQRS](/docs/tutorial/commands-cqrs) | 40 min | Command bus, handlers, middleware pipeline |
| 4 | [Projections & Queries](/docs/tutorial/projections) | 45 min | Build read models, queries, real-time updates |
| 5 | [Testing](/docs/tutorial/testing) | 35 min | BDD tests, assertions, integration testing |
| 6 | [Deployment and operations](/docs/tutorial/production) | 40 min | Metrics, tracing, deployment, best practices |

## Before you start

Use the Go version in [go.mod](https://github.com/AshkanYarmoradi/go-mink/blob/develop/go.mod)
or newer. The first chapter uses Docker Compose to run PostgreSQL. You can
work on aggregate tests without a database. Keep API and database credentials
out of examples and use an isolated database for integration tests.

For the complete storage and delivery model see the [package map](/docs/getting-started/architecture).
For a standalone runnable example see [examples/basic](https://github.com/AshkanYarmoradi/go-mink/tree/develop/examples/basic).

[Begin with project setup](/docs/tutorial/setup)
