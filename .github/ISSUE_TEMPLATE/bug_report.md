---
name: Bug report
about: Report a problem to help us improve go-mink
title: ''
labels: bug
assignees: ''
---

**Describe the bug**
A clear and concise description of what the bug is.

**Minimal reproduction**
The smallest possible Go snippet (or link to a repo) that reproduces the problem:

```go
// go-mink version, adapter, and the code that triggers the bug
```

Steps to reproduce, if the snippet needs them:
1. ...
2. ...

**Expected behavior**
What you expected to happen.

**Actual behavior**
What actually happened. Include the error and a sanitized trace. Remove credentials, personal data and connection strings. Report security issues through the private process in SECURITY.md.

**Environment**
 - go-mink version: [e.g. v1.0.0 — run `go list -m go-mink.dev`]
 - Go version: [e.g. 1.27.5 — run `go version`]
 - Adapter, server version and any middleware wrapping the adapter
 - For concurrency issues, include transaction isolation, connection count and the order of steps on each connection
 - OS: [e.g. macOS 15, Ubuntu 24.04, Windows 11]

**Additional context**
Anything else that might help — related configuration, whether it's intermittent, recent changes, etc.
