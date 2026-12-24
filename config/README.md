# Netgex Configuration Package

This package holds the configuration of a netgex server as one Go struct,
`config.Config`, read from environment variables with
[kelseyhightower/envconfig](https://github.com/kelseyhightower/envconfig).

## Features

- Environment variable support with defaults
- Type-safe configuration via Go structs with struct tags
- Settings for the gRPC, gateway, metrics and pprof servers, and for telemetry

## Usage

### From environment variables

```go
package main

import (
	"context"
	"log"
	"log/slog"

	"github.com/legrch/netgex/config"
	"github.com/legrch/netgex/server"
)

func main() {
	// Reads NETGEX_GRPC_ADDRESS and so on; a variable without the prefix, such
	// as GRPC_ADDRESS, is read when the prefixed one is not set.
	cfg, err := config.LoadFromEnv("NETGEX")
	if err != nil {
		log.Fatalf("Failed to load config: %v", err)
	}

	// The logger is not part of the configuration; it is an option.
	srv := server.NewServer(
		server.WithConfig(cfg), // first: it replaces the whole configuration
		server.WithLogger(slog.Default()),
	)

	if err := srv.Run(context.Background()); err != nil {
		log.Fatal(err)
	}
}
```

### In code

Start from `config.NewConfig()`, which holds the defaults. A `config.Config`
written as a literal has every field at its zero value: pprof, reflection, health
checks and Swagger off, no addresses, a zero close timeout.

```go
cfg := config.NewConfig()
cfg.CloseTimeout = 15 * time.Second
cfg.GRPCAddress = ":50051"
cfg.PprofEnabled = false

srv := server.NewServer(server.WithConfig(cfg))
```

`server.WithConfig` replaces the configuration, including what options such as
`server.WithGRPCAddress` set before it. Pass it first.

## Environment Variables

These are the variables of `config.Config` itself. Where `<PREFIX>` is the prefix
given to `config.LoadFromEnv`, each is read as `<PREFIX>_NAME`, then as `NAME`, and so are those of
telemetry.

| Variable                   | Description                                          | Default       |
|----------------------------|------------------------------------------------------|---------------|
| `LOG_LEVEL`                | Log level: `debug`, `info`, `warn`, `error`, in any case | `info`        |
| `CLOSE_TIMEOUT`            | Drain period of each server on shutdown              | `10s`         |
| `GRPC_ADDRESS`             | gRPC server address                                  | `:9090`       |
| `HTTP_ADDRESS`             | HTTP/REST gateway address                            | `:8080`       |
| `METRICS_ADDRESS`          | Metrics server address                               | `:9091`       |
| `PPROF_ENABLED`            | Run the pprof server                                 | `true`        |
| `PPROF_ADDRESS`            | pprof server address                                 | `:6060`       |
| `HTTP_READ_TIMEOUT`        | Gateway: whole request, headers and body             | `30s`         |
| `HTTP_READ_HEADER_TIMEOUT` | Gateway: request headers                             | `5s`          |
| `HTTP_WRITE_TIMEOUT`       | Gateway: whole response; `0` keeps streams alive     | `0s`          |
| `HTTP_IDLE_TIMEOUT`        | Gateway: idle keep-alive connection                  | `120s`        |
| `REFLECTION_ENABLED`       | Enable gRPC reflection                               | `true`        |
| `HEALTH_CHECK_ENABLED`     | Enable the gRPC health service                       | `true`        |
| `GRPC_RECOVERY_DISABLED`   | Let a panic in a gRPC call end the process           | `false`       |
| `GRPC_REQUEST_LOGGING`     | Log one line per gRPC call                           | `false`       |
| `GRPC_CALL_SPANS_DISABLED` | Do not record a span for every gRPC call             | `false`       |
| `SPLASH_DISABLED`          | Do not print the startup banner                      | `false`       |
| `SWAGGER_ENABLED`          | Enable the Swagger UI                                | `true`        |
| `SWAGGER_DIR`              | Directory containing swagger files                   | `./api`       |
| `SWAGGER_BASE_PATH`        | Base path for the Swagger UI                         | `/`           |
| `SERVICE_NAME`             | Service name used by telemetry                       | `netgex`      |
| `SERVICE_VERSION`          | Service version used by telemetry                    | `0.0.0`       |
| `ENVIRONMENT`              | Deployment environment used by telemetry             | `development` |

The `Telemetry` field groups the tracing, metrics, logging, profiling and
OpenTelemetry settings (`TRACING_*`, `METRICS_*`, `LOGGING_*`, `PROFILING_*`,
`OTEL_*`). See `config.go` for every variable and [docs/telemetry.md](../docs/telemetry.md)
for what they do.

## CORS Configuration

CORS has no environment variables. The gateway sends no CORS headers unless the
server is built with `server.WithGatewayCORS`:

```go
server.WithGatewayCORS(cors.Options{
	AllowedOrigins: []string{"https://example.com"},
})
```

A zero `cors.Options{}` allows every origin.

## JSON Configuration

The gateway's JSON marshaling is not part of `config.Config`. Pass
`runtime.WithMarshalerOption` to `server.WithGatewayMuxOptions`; the main README
shows an example.
