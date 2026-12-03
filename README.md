# t1k-go

Go implementation of the T1K protocol for [Chaitin/SafeLine](https://github.com/chaitin/safeline) Web Application Firewall.

## Detection and shutdown

Existing detection methods remain available. HTTP detection uses the request's
context; the other legacy methods use a 60-second default budget. New
`DetectHttpRequestWithContext`, `DetectRequestWithContext`,
`DetectRequestInCtxWithContext`, `DetectResponseInCtxWithContext` and
`DetectWithContext` methods accept an execution context separately from the
protocol's `detection.DetectionContext`. An explicit caller deadline is preserved.

The built-in HTTP adapters buffer the body before borrowing a WAF connection,
so a slow HTTP upload or upstream response does not occupy the detection pool
or delay SDK shutdown. Configure HTTP transport read timeouts (for example,
`http.Server.ReadTimeout`) to bound that input read. A detection context only
interrupts pool waiting, dialing and WAF socket I/O; it cannot interrupt an
arbitrary caller-owned body reader. If its deadline expires during buffering,
the SDK returns the context error once the body read finishes, without sending
the detection. Custom `Request`/`Response` implementations and manual `GetConn`
users remain responsible for input I/O performed while holding a connection.

```go
server, err := t1k.New("127.0.0.1:8000")
if err != nil {
    return err
}
defer server.Close()

ctx, cancel := context.WithTimeout(request.Context(), 2*time.Second)
defer cancel()
result, err := server.DetectHttpRequestWithContext(ctx, request)
```

Built-in dialing defaults to 3 seconds; `NewWithTimeout` and
`NewWithPoolSizeWithTimeout` accept a positive dial timeout. To cancel custom
dialing, use `NewFromSocketFactoryContext[WithPoolSize]` or
`UpdateSockFactoryContext`. Legacy factories remain supported but must bound
their own work: the SDK cannot interrupt a function that ignores context.
Use `UpdateSockErrorHandler` when changing the error hook concurrently.

Constructors connect lazily. Applications that must validate the full pool at
startup can call `Warmup(ctx)` before serving requests. Warmup returns all leases
even on partial failure; call `Shutdown(ctx)` to release successful connections
if startup is aborted. Existing applications do not need to enable warmup.

The business connection pool no longer sends periodic heartbeats;
`T1K_HEARTBEAT_INTERVAL` has no effect. Optional service health checks configured
through `UpdateHealthCheckConfig` use separate connections. Explicit connection
`Heartbeat()` calls retain a 3-second budget.

Before reusing a native TCP connection on Linux, macOS, BSD and Solaris, the
pool performs a nonblocking peek for an already received FIN/RST. Closed idle
connections are discarded before any new detection is sent. The pool prefers
other healthy idle connections, then dials within the original deadline and
pool capacity. This does not send heartbeat traffic
or consume response bytes. A peer can still close after the check. Other
platforms and custom/wrapped connections retain transport-error handling;
the SDK does not unwrap TLS or custom protocols to inspect their raw socket.

Detection on a reused connection reconnects once only if a transport write fails
before any bytes have been written during that call. Reconnection and the second
attempt share the original deadline and pool capacity reservation. Any partial
write or response read failure is returned without retrying, so a detection that
may already have reached the server is never submitted again. Fresh-connection
failures, input errors, protocol errors and canceled calls are not retried.

`Close()` is idempotent and waits for borrowed connections. `Shutdown(ctx)`
also waits gracefully, but interrupts in-flight sockets if its context expires.
Manual `GetConn`/`GetConnWithContext` users must pair every acquisition with
`PutConn`. A legacy factory may finish after shutdown; its late socket is closed.

Detection replies without a verdict or with conflicting verdicts now return a
protocol error. Heartbeat ACK framing remains compatible. Body read errors are
returned instead of silently omitting the body; replay preserves ownership of
the original body's `Close`. Body detection remains unlimited by default;
no new protocol reply size limit is imposed.
The one-byte verdict length is checked before its payload is read. T1K 3.0
defines variable payload lengths as uint32 without a smaller application
limit; enforcing a smaller reply budget would require an agreed SDK policy,
not a wire-format change.

HTTP request and response adapters expose `MaxBodySize` (bytes, `uint32`). Set it
before detection; zero preserves full-body detection. For example, set
`wrapped.MaxBodySize = 1 << 20` on the `*detection.HttpRequest` returned by
`MakeHttpRequest` / `MakeHttpRequestInCtx`, or on `*detection.HttpResponse` from
`MakeHttpResponseInCtx`, to inspect at most 1 MiB. Context-aware HTTP callers can
use `MakeContextWithRequest`, set `dc.Request.(*detection.HttpRequest).MaxBodySize`,
then call `DetectRequestInCtxWithContext`. The convenience `DetectHttpRequest`
methods retain their unlimited default; custom `Request`/`Response` implementations
control their own body reads.

A positive limit reads only the prefix, without probing or draining the suffix.
Reaching the limit is not a detection error. The original HTTP body is restored
as the consumed prefix followed by the unread stream, and remains owned by the
HTTP caller. Forwarding can therefore transmit the complete body after detection.
Bytes beyond the limit are not inspected. Headers remain intact, including an
original Content-Length larger than the detected prefix.

`DetectHttpRequest` extracts client and TLS metadata. It uses
`http.LocalAddrContextKey` for the actual listener endpoint when present, with
the legacy Host fallback otherwise. Custom detection requests and explicitly
constructed detection contexts remain responsible for their own metadata.

Health-check statistics should be read through `HealthCheckStats()` rather
than the compatibility `Stats` pointer during concurrent operation.

## Validation

```sh
go test -race ./...
```

