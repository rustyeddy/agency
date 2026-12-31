# ADR 0001: Build the CLI and daemon from the public Go SDK

Status: Accepted

Date: 2026-12-27

## Context

Some applications need state machines inside their own process. Others
need a long-running service that owns execution across client disconnects.
The existing `internal/` packages cannot be imported by independent Go modules.
Requiring clients to launch a command or run a local server would add an
operational dependency to every embedded application.

## Decision

Expose reusable functionality through public Go packages. The host can
construct and run an engine directly. Build the CLI and daemon as consumers
of those packages. Provide a remote client for the same instance management
operations, subject to server capabilities and authorization. Keep workflow
policy and validation in the SDK. See [SDK architecture](../sdk-architecture.md).

## Consequences

Applications control embedded lifecycles and can register native Go code.
Remote clients select definitions installed on the server. We must maintain
public API compatibility and test both implementations of the shared contract.
Wire format, authentication and daemon packaging need separate decisions.

[ADR 0008](0008-external-workflows.md) makes most of those decisions, and amends
this one: remote clients may also register definitions, as data only.
