# 0022: An observer interface in the core, OpenTelemetry in a package of its own

- Status: Accepted
- Date: 2026-12-01

## Context

The gateway reported logs and audit events only. Monitoring needs metrics and traces: connections, logins, operations with their duration and outcome, bytes transferred, and the S3 calls behind an operation.

The event hook does not serve for this. An event is emitted when something is done, so nothing can be measured from its start, nothing in progress can be counted, and no context reaches the S3 calls.

The library is embedded in other programs. Building OpenTelemetry into the core would make every one of them link it.

## Decision

Add an `Observer` interface to the core package, free of any telemetry dependency. It is told when a connection opens and closes, the outcome of each authentication, and the start and end of each SFTP operation. For an operation it returns the context that the operation's S3 calls are made with.

An operation on an open file or directory lasts from the open to the close of the handle.

Add `Server.ConfigureS3`, a function that changes the options of the S3 client of each connection.

Implement metrics and traces with OpenTelemetry in the package `otelsftp`, in the same module. S3 calls become child spans through the AWS SDK's own tracing support, adapted with `smithyoteltracing`.

The reference server enables it with `-otel` and exports over OTLP/HTTP.

## Consequences

- A program that does not import `otelsftp` does not link OpenTelemetry, although the module's `go.mod` lists it.
- Another telemetry system can be attached by implementing `Observer`.
- A read or a write is one span and one duration for the whole transfer, which is what a user experiences, and it can be very long.
- Bytes are known to the observer when a file is closed, so a byte counter moves in steps.
- `ConfigureS3` gives the embedding program control over the S3 client that it did not have. It can break the gateway, for example by setting credentials.
- Events and the observer report some things twice. They stay separate because their consumers differ: audit wants a durable record of what a user did, monitoring wants numbers.
- Rejected: the OpenTelemetry instrumentation of the AWS SDK from opentelemetry-go-contrib (`otelaws`). It is deprecated and pulls in the SDK modules of other AWS services.
