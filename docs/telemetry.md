# NetGeX Telemetry Guide

This guide explains how to configure observability in NetGeX using the telemetry system.

## Overview

NetGeX includes a comprehensive observability system supporting:

- **Tracing**: Distributed request tracing with OpenTelemetry or Jaeger
- **Metrics**: Prometheus or OTLP metrics
- **Logging**: Structured logging with slog
- **Profiling**: Continuous profiling with Pyroscope or pprof

## Configuration

You can configure telemetry through:

1. Environment variables
2. Go code with functional options
3. Docker Compose files

### Using Environment Variables

```bash
# Service Info
export SERVICE_NAME=netgex
export SERVICE_VERSION=1.0.0
export ENVIRONMENT=production

# Unified OpenTelemetry Configuration (preferred approach)
export OTEL_ENABLED=true
export OTEL_ENDPOINT=otel-collector:4318
export OTEL_INSECURE=true
export OTEL_HEADERS="Authorization=Basic $API_KEY"  # Optional headers
export OTEL_TRACES_ENABLED=true
export OTEL_METRICS_ENABLED=true
export OTEL_LOGS_ENABLED=false  # Experimental
export OTEL_SAMPLE_RATE=0.1  # 10% sampling in production

# Legacy Configuration (still supported)
# Tracing Configuration
export TRACING_ENABLED=true
export TRACING_BACKEND=otlp  # Options: otlp, jaeger, none
export TRACING_ENDPOINT=otel-collector:4318
export TRACING_INSECURE=true
export TRACING_SAMPLE_RATE=0.1  # 10% sampling in production

# Metrics Configuration
export METRICS_ENABLED=true
export METRICS_BACKEND=prometheus  # Options: prometheus, otlp, none
export METRICS_PATH=/metrics
export METRICS_ADDRESS=:9091

# Logging Configuration
export LOGGING_ENABLED=true
export LOGGING_BACKEND=stdout  # global also makes the logger the default one of slog

# Profiling Configuration
export PROFILING_ENABLED=true
export PROFILING_BACKEND=pyroscope  # Options: pyroscope, pprof, none
export PROFILING_ENDPOINT=http://pyroscope:4040
export PROFILING_TYPES=cpu,heap  # Also alloc, goroutine, mutex, block
```

An OTLP endpoint is `host:port`, for which the `INSECURE` setting selects `http` or `https`,
or a URL with either, which may have a path before `/v1/traces` and `/v1/metrics`, but no
user or query: credentials go in the headers. An
`http://` URL with `INSECURE=false` stops the start. OTLP goes over HTTP, usually to port
4318, never over gRPC. A Pyroscope endpoint is a URL, which may
have a user and a password for basic authentication: `https://user:token@host`.
For the `mutex` and `block` profiles, turn the sampling on in the application with
`runtime.SetMutexProfileFraction` and `runtime.SetBlockProfileRate`.

The sample rate is a share of all traces, chosen by the ID of the trace. The decision of
the caller is not followed, as anyone could make it: services that share traces need
the same rate for whole ones.

### Using Server Options

```go
// Basic usage - enable all telemetry with default settings
srv := server.NewServer(
    server.WithTelemetry(),
)

// Advanced usage - configure specific backends (legacy approach)
srv := server.NewServer(
    server.WithTelemetry(),
    server.WithTracingBackend("otlp", "otel-collector:4318"),
    server.WithMetricsBackend("prometheus", ""),
    server.WithProfilingBackend("pprof", ""),
)

// OpenTelemetry unified approach (preferred)
srv := server.NewServer(
    server.WithTelemetry(),
    server.WithOTEL("otel-collector:4318", true),  // endpoint, insecure
    server.WithProfilingBackend("pprof", ""),  // Profiling is configured separately
)
```

## Unified OpenTelemetry vs Legacy Configuration

NetGeX now supports two approaches to telemetry configuration:

1. **Unified OpenTelemetry (OTEL)** - The preferred approach that configures all signals (traces, metrics, logs) through a single provider. This simplifies configuration and follows the OpenTelemetry project's vision of unified observability.

2. **Legacy Configuration** - Configures each signal separately with different backends. Still supported for backward compatibility and when you need more fine-grained control.

### When to use Unified OTEL:

- For new applications
- When using an OpenTelemetry Collector
- When sending all telemetry data to the same endpoint
- For simplified configuration

### When to use Legacy Configuration:

- When you need different backends for different signals
- When integrating with non-OTLP systems
- When you need maximum flexibility

## Deployment Scenarios

### Local Development with OpenTelemetry

For local development with a full observability stack:

```bash
cd examples/docker-compose/otlp-local
docker-compose up
```

This starts:
- Your application
- OpenTelemetry Collector
- Prometheus
- Tempo (for traces)
- Pyroscope (for profiles)
- Grafana (UI for all data)

### Legacy Systems (Prometheus + Jaeger + pprof)

For integrating with existing Prometheus + Jaeger setups:

```bash
cd examples/docker-compose/legacy
docker-compose up
```

This starts:
- Your application
- Prometheus
- Jaeger
- Grafana
- pprof endpoint (for on-demand profiling)

### Grafana Cloud Integration

For production use with Grafana Cloud:

```bash
# Set your API key
export GRAFANA_CLOUD_API_KEY=your-api-key

cd examples/docker-compose/grafana-cloud
docker-compose up
```

Configuration:
```go
srv := server.NewServer(
    // Cloud endpoints
    // The OTLP address of your stack; OTEL_EXPORTER_OTLP_HEADERS has its credentials.
    // Say https: a host and a port alone would go without TLS.
    server.WithTracingBackend("otlp", "https://otlp-gateway-prod-us-central-0.grafana.net/otlp"),
    server.WithMetricsBackend("otlp", "https://otlp-gateway-prod-us-central-0.grafana.net/otlp"),
)
```

## Relationship with Logging

The telemetry system integrates with logging in several ways:

1. **Using WithLogger**: If you provide a logger with `server.WithLogger(logger)`, the telemetry system uses it, with the service attributes added to its own lines.

2. **Level, format and output**: They are those of the logger. Without `WithLogger` the default `slog` logger is used, and `LOG_LEVEL` sets its level as long as the application has not replaced it. `LOGGING_LEVEL`, `LOGGING_FORMAT`, `LOGGING_FILE_PATH` and `LOGGING_ENDPOINT` have no effect.

3. **OTLP Logging**: Logs are not exported over OTLP.

4. **Service attributes**: The lines that telemetry itself writes get the service, version and environment, and with `LOGGING_BACKEND=global` so do those written through `slog.Default()`. To have them on every line of the server, give `WithLogger` a logger that already has them.

Example:
```go
// Your custom logger
logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))

// Telemetry will respect and enhance your logger
srv := server.NewServer(
    server.WithLogger(logger),
    server.WithTelemetry(),
)
```

## FAQ

### Do I need to use both `WithLogger` and configure `Telemetry.Logging`?

No. If you use `WithLogger`, that logger is used. `Telemetry.Logging` only switches the service attributes on the lines of telemetry and, with the backend `global`, makes the logger the default one.

### How do I use pprof instead of Pyroscope?

Set `PROFILING_BACKEND=pprof` or use `server.WithProfilingBackend("pprof", "")`. The pprof endpoint will be available at the address configured with `PPROF_ADDRESS` (default `:6060`).

### How can I see what telemetry is enabled?

The server splash screen shows active telemetry backends:

```
 ╭──────────────────────────────────────────╮
 │   NetGeX API Server                      │
 │   Version: 1.0.0                         │
 ├──────────────────────────────────────────┤
 │   gRPC:       :9090                      │
 │   HTTP:       :8080                      │
 │   Metrics:    :9091                      │
 │   pprof:      :6060                      │
 ├──────────────────────────────────────────┤
 │   ✓ gRPC Reflection                      │
 │   ✓ Health Checks                        │
 │   ✓ Tracing (otlp)                       │
 │   ✓ Metrics (prometheus)                 │
 │   ✓ Profiling (pprof)                    │
 ╰──────────────────────────────────────────╯
```

## Recommended Configuration

### Development

```go
srv := server.NewServer(
    server.WithTelemetry(),
    server.WithTracingBackend("otlp", "otel-collector:4318"),
    server.WithMetricsBackend("prometheus", ""),
    server.WithProfilingBackend("pprof", ""),
)
```

### Production (Grafana Cloud)

```go
srv := server.NewServer(
    server.WithTelemetry(),
    // The OTLP address of your stack; OTEL_EXPORTER_OTLP_HEADERS has its credentials.
    // Say https: a host and a port alone would go without TLS.
    server.WithTracingBackend("otlp", "https://otlp-gateway-prod-us-central-0.grafana.net/otlp"),
    server.WithMetricsBackend("otlp", "https://otlp-gateway-prod-us-central-0.grafana.net/otlp"),
)
```

### Production (Self-hosted)

```go
srv := server.NewServer(
    server.WithTelemetry(),
    server.WithTracingBackend("otlp", "tempo:4318"),
    server.WithMetricsBackend("prometheus", ""),
    server.WithProfilingBackend("pyroscope", "http://pyroscope:4040"),
)
``` 
## The `global` logging backend and package `log`

With `LOGGING_BACKEND=global` the server makes its logger the default one with
`slog.SetDefault` once it has started. `slog.SetDefault` also redirects package
`log` into that logger, unless the logger's handler is slog's own default handler.
The server publishes the handler of your logger, with the service attributes, and
not the guarded wrapper it uses for its own lines.

There is a trap in slog itself: a handler that writes **through package `log`**
(for example one that calls `log.Print`, or the handler of a process that never
configured one, while `log`'s output is redirected into the default logger)
deadlocks inside slog once it is the default: `log.Print` holds the lock of package
`log` while it calls the redirected output, which calls the handler, which calls
`log.Print` again. Do not use the `global` backend with such a handler; give the
server a handler that writes to a file or a descriptor of its own.

The servers of a process call `slog.SetDefault` one at a time, under a lock that is
held for nothing else and never together with the lock of the publications. One that
is stuck there, behind a writer that holds the lock of package `log` for good, holds
up only the servers that set the default logger after it; no server is kept from
publishing its providers.

## OpenTelemetry globals and the error handler

The first server of a process installs three objects of netgex into the
OpenTelemetry globals: a tracer provider, a meter provider and a propagator that
delegate to the providers of the server that published last. Every later server,
and every stop, only changes what they delegate to; the globals are written once
per process, with no lock of netgex held. A server that needs a global that another
is still writing waits for it, until its context ends, before its workers start. A
provider the application set before the first server published is replaced for
good, and one it sets afterwards makes the following servers non-global.

There is a trap in OpenTelemetry itself (seen in v1.35): when the first provider is set,
it reports the invalid instruments it had buffered to the error handler while it
holds its own delegate lock. An error handler that calls `otel.Meter` (to count
the errors, say) then waits for that lock, and the setter never returns. Do not
create instruments from the error handler: create them first, or count with an
atomic. netgex confines the damage to OpenTelemetry: no lock of netgex is held, so every
`Shutdown` goes on while one setter is stuck, and a server that waits for it gives
up when its context ends.

A second limit of OpenTelemetry: it hands the package-level meters and instruments
taken before any provider was set over to the first provider, once, inside the setter,
and reports every instrument the provider refuses to your error handler there (by
default, a line through package `log`, so into your default logger). If that handler,
or the log handler behind it, panics or ends the goroutine with `runtime.Goexit`
during that first handover, it stops where it is and is not repeated: the instruments
still waiting stay disconnected for good. netgex does not intercept this, and the fix
belongs in your handlers: they must not panic or exit there.

Each global is written once: a setter that does not return marks it failed for the
rest of the process, and the servers that follow publish nothing for it and run with
their own providers. The first server publishes its providers and then writes, so
the handover above reaches its meter provider; a server that waits for it publishes
after the write, and one that gives up while it waits was never current.

Observable instruments (and `RegisterCallback`) stay with the meter provider that
created them: register the callback on instruments of one provider and one meter
scope (name, version, schema URL and attributes alike). A mix of providers or scopes,
or an instrument of a meter without a provider, makes `RegisterCallback` return an
error with a registration that is safe to `Unregister`, and registers nothing.

### What netgex guards, and what it cannot

netgex guards a panic in a log handler it calls (the record is dropped), in the
`Error`, `Unwrap` or `GRPCStatus` method of an error it reads, and in `PreRun` (the
processes prepared before it are stopped, the addresses released, and the panic goes
on to the caller of `Run`).

It does not guard, and these end the program as in 1.2.0: a panic in `Process.Run` or
`Process.Shutdown`, in a `RegisterHTTP` registrar (it runs inside the gateway's `Run`),
or in the OpenTelemetry error handler on a goroutine of the SDK, an exporter or a
reader. Recovering them would hide a crash, so they end the program as a panic in any
goroutine of the Go runtime does.

Handlers must return: a log handler or an `Error` method that blocks for good holds up
the step that called it, and netgex puts no time limit on a log call. And
`runtime.Goexit` cannot be intercepted in Go: a log handler, an
`Error`/`Unwrap`/`GRPCStatus` method or a process that ends a goroutine of netgex's
with it is unsupported, and resources may then not be released.
