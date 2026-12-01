# 0001: Build sssftp as a library with pluggable interfaces

- Status: Accepted
- Date: 2026-12-01

## Context

sssftp will be used inside a multi-tenant cloud service. User authentication and other tenant-specific behavior must integrate with that service's internal systems, which differ per operator and are not known to this repository. During the proof of concept, reading users from a static file is enough.

## Decision

sssftp is a library and framework. Tenant-specific behavior, starting with authentication, is defined as Go interfaces. An operator builds their own server binary that embeds sssftp and supplies implementations.

The repository ships a reference server, `cmd/sssftp`, with simple implementations for the proof of concept and local use.

## Consequences

- Operators can integrate with internal APIs without forking.
- The interfaces are a public API and need care when they change.
- Rejected: a standalone server with external hooks (HTTP or command). It forces a wire protocol on every integration and is heavier to operate.
