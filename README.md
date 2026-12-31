# NetGeX - Go Network and gRPC Extensions

[![Go Reference](https://pkg.go.dev/badge/github.com/legrch/server.svg)](https://pkg.go.dev/github.com/legrch/netgex)
[![Go Report Card](https://goreportcard.com/badge/github.com/legrch/netgex)](https://goreportcard.com/report/github.com/legrch/netgex)
[![License](https://img.shields.io/github/license/legrch/netgex)](LICENSE)
[![Release](https://img.shields.io/github/v/release/legrch/netgex)](https://github.com/legrch/netgex/releases)

NetGeX is a comprehensive toolkit for building robust gRPC and HTTP/REST services in Go with integrated support for metrics, profiling, health checks, and graceful shutdown management.

## Overview

This package offers a unified approach to create and manage various server components:
- gRPC servers with reflection and health checks
- HTTP/REST gateway for gRPC services
- Metrics servers for Prometheus
- Profiling servers with pprof
- Panic recovery and optional request logging for gRPC calls
- Graceful shutdown management
- Environment-based configuration
- JSON marshaling customization
- CORS configuration

## Package Structure

- `server/` - Main server implementation
- `service/` - Service registration interfaces
- `worker/` - Background workers that work in passes and run as a server process, with no other library
- `scheduler/` - Periodic jobs with locks, audit and metrics that run as a server process
- `scheduler/pglock/` - Optional PostgreSQL advisory locks for scheduled jobs
- `config/` - Configuration utilities
- `clientaddr/` - The network address a call came from, for limits on callers without an account
- `command/` - The table of the commands of a program, and a `main` that ends on a signal
- `errx/` - Transport-neutral error definitions and occurrences
- `httpx/` - Middlewares for the HTTP side of a server
- `refusal/` - The errors with which an API refuses a call
- `ratelimit/` - Limits how often something may happen for each key, in the memory of one process
- `rpc/` - Calls to the methods of a `connect.Server` from transports that are not HTTP
- `transports/` - The methods of a `connect.Server` on other transports:
  - `cli/` - as commands of a program
  - `grpc/` - on a gRPC server and, through grpc-gateway, on HTTP
  - `inproc/` - for the other modules of the process; deprecated
  - `mcp/` - as tools of an assistant
  - `schedule/` - as scheduled jobs
  - `stream/` - over one stream of bytes, such as stdin and stdout, with a client
  - `socket/` - over a private Unix socket, for processes of one user
- `proto/` - The options with which a contract says how its methods open
- `interceptors/` - Optional interceptors for a `connect.Server`
- `splash/` - Terminal startup display
- `internal/` - What several packages share and nobody else can import: `safe/`, which calls code of the
  application that may panic, and `testkit/` for the tests
- `tests/` - The tests that are not unit tests, see [Tests](#tests)
- `examples/` - Example implementations

What only one package uses is in the `internal/` of that package: `server/internal/` has the gRPC,
gateway, metrics and profiling servers, the telemetry and the interceptors of `server/`.

## Usage

### Prerequisites
- Go 1.27+
- Protocol buffer compiler (for gRPC services)
- gRPC Gateway (for HTTP/REST support)

### Installation

```bash
go get -u github.com/legrch/netgex
```

### Configuration

`config.LoadFromEnv` reads these environment variables; pass its result to the
server with `server.WithConfig`:

| Variable | Description | Default |
|----------|-------------|---------|
| `LOG_LEVEL` | Logging level | `info` |
| `GRPC_ADDRESS` | gRPC server address | `:9090` |
| `HTTP_ADDRESS` | HTTP/REST gateway address | `:8080` |
| `METRICS_ADDRESS` | Metrics server address | `:9091` |
| `PPROF_ENABLED` | Enable the pprof server | `true` |
| `PPROF_ADDRESS` | pprof server address | `:6060` |
| `GRPC_RECOVERY_DISABLED` | Let a panic in a gRPC call end the process | `false` |
| `GRPC_REQUEST_LOGGING` | Log one line per gRPC call | `false` |
| `GRPC_CALL_SPANS_DISABLED` | Do not record a span for every gRPC call | `false` |
| `SPLASH_DISABLED` | Do not print the startup banner | `false` |
| `REFLECTION_ENABLED` | Enable gRPC reflection | `true` |
| `HEALTH_CHECK_ENABLED` | Enable health checks | `true` |
| `CLOSE_TIMEOUT` | Timeout for graceful shutdown | `10s` |
| `SWAGGER_ENABLED` | Enable Swagger UI | `true` |
| `SWAGGER_DIR` | Directory containing swagger files | `./api` |
| `SWAGGER_BASE_PATH` | Base path for swagger UI | `/` |

### Components

#### Service Registrar

The `service.Registrar` interface defines the contract for services that can register with both gRPC and HTTP/REST servers:

```go
type Registrar interface {
	// RegisterGRPC registers the gRPC service with the gRPC server
	RegisterGRPC(*grpc.Server)

	// RegisterHTTP registers the HTTP/REST handlers with the gateway mux
	RegisterHTTP(context.Context, *runtime.ServeMux, string, []grpc.DialOption) error
}
```

#### Main Server

The `server.Server` provides a unified way to initialize and run your application with all components:

```go
// Create server options
opts := []server.Option{
	server.WithLogger(logger),
	server.WithServices(myService),
	server.WithCloseTimeout(5 * time.Second),
	server.WithGRPCAddress(":50051"),
	server.WithHTTPAddress(":8080"),
	server.WithReflection(true),
	server.WithHealthCheck(true),
	server.WithGatewayCORS(corsOptions),
	server.WithSwaggerDir("./api/swagger"),
	server.WithSwaggerBasePath("/api/v1"),
}

// Create server
srv := server.NewServer(opts...)

// Run the server
if err := srv.Run(ctx); err != nil {
	logger.Error("server error", "error", err)
	os.Exit(1)
}
```

### Complete Example

Here's a complete example of using the server package:

```go
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/legrch/netgex/server"
	"github.com/legrch/netgex/service"
	"github.com/rs/cors"
	"google.golang.org/grpc"
)

func main() {
	// Create a context that will be canceled on SIGINT or SIGTERM
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	// Create a logger
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))

	// Create service registrars
	myService := NewMyServiceRegistrar()

	// Create CORS options
	corsOptions := cors.Options{
		AllowedOrigins: []string{"*"},
		AllowedMethods: []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
		AllowedHeaders: []string{"Accept", "Content-Type", "Content-Length", "Accept-Encoding", "Authorization"},
	}

	// Create server options
	opts := []server.Option{
		server.WithLogger(logger),
		server.WithServices(myService),
		server.WithCloseTimeout(5 * time.Second),
		server.WithGRPCAddress(":50051"),
		server.WithHTTPAddress(":8080"),
		server.WithReflection(true),
		server.WithHealthCheck(true),
		server.WithGatewayCORS(corsOptions),
		server.WithSwaggerDir("./api/swagger"),
		server.WithSwaggerBasePath("/api/v1"),
	}

	// Create server
	srv := server.NewServer(opts...)

	// Run the server
	if err := srv.Run(ctx); err != nil {
		logger.Error("server error", "error", err)
		os.Exit(1)
	}
}

// NewMyServiceRegistrar creates a new service registrar
func NewMyServiceRegistrar() service.Registrar {
	// Implement your service registrar here
	return &myServiceRegistrar{}
}

// myServiceRegistrar implements the service.Registrar interface
type myServiceRegistrar struct{}

// RegisterGRPC registers the gRPC service with the gRPC server
func (s *myServiceRegistrar) RegisterGRPC(server *grpc.Server) {
	// Register your gRPC service here
	// Example: pb.RegisterMyServiceServer(server, s.service)
}

// RegisterHTTP registers the HTTP/REST handlers with the gateway mux
func (s *myServiceRegistrar) RegisterHTTP(ctx context.Context, mux *runtime.ServeMux, endpoint string, opts []grpc.DialOption) error {
	// Register your HTTP/REST handlers here
	// Example: return pb.RegisterMyServiceHandlerFromEndpoint(ctx, mux, endpoint, opts)
	return nil
}
```

## Configuration Options

The server package provides the following configuration options:

### Basic Options
- `WithLogger(logger *slog.Logger)` - Sets the logger for the server
- `WithConfig(config *config.Config)` - Replaces the configuration of the server: pass it first, before the switches below, or it discards them
- `WithCloseTimeout(timeout time.Duration)` - Sets the timeout for graceful shutdown
- `WithGRPCAddress(address string)` - Sets the gRPC server address
- `WithHTTPAddress(address string)` - Sets the HTTP server address
- `WithMetricsAddress(address string)` - Sets the metrics server address
- `WithPprofAddress(address string)` - Sets the pprof server address
- `WithPprof(enabled bool)` - Enables or disables the pprof server
- `WithSwagger(enabled bool)` - Enables or disables the Swagger UI
- `WithSplash(enabled bool)` - Enables or disables the startup banner
- `WithSwaggerDir(dir string)` - Sets the directory containing swagger files
- `WithSwaggerBasePath(path string)` - Sets the base path for swagger UI
- `WithReflection(enabled bool)` - Enables or disables gRPC reflection
- `WithHealthCheck(enabled bool)` - Enables or disables health checks
- `WithHealthServer(healthServer *health.Server)` - Serves health checks from a server the application can set statuses on
- `WithClientAddress(source clientaddr.Source)` - Puts the address a call came from in its context, see [The address of a client](#the-address-of-a-client)
- `WithReadiness(checks ...ReadinessCheck)` - Serves `GET /readyz` on the gateway, see [Readiness](#readiness)
- `WithRecovery(enabled bool)` - Enables or disables panic recovery (on by default)
- `WithCallSpans(enabled bool)` - Enables or disables the span recorded for every gRPC call when tracing is on (on by default; turn it off when otelgrpc records the calls)
- `WithPanicHandler(handler func(ctx context.Context, method string, p any))` - Calls handler with every panic the recovery catches, to report it
- `WithRequestLogging(enabled bool)` - Enables or disables one log line per handled gRPC call, with what the handler returned (off by default)
- `WithRequestLogErrors(enabled bool)` - Adds the original error of a failed call to its line; it may contain private information (off by default)
- `WithRequestLogRefusals(enabled bool)` - With `false`, a line below error level leaves out an error that is a gRPC status itself (on by default)
- `WithServices(registrars ...service.Registrar)` - Sets the service registrars
- `WithProcesses(processes ...Process)` - Adds additional processes to the server

### Server Options
- `WithGRPCServerOptions(options ...grpc.ServerOption)` - Sets additional options for the gRPC server
- `WithGRPCUnaryInterceptors(interceptors ...grpc.UnaryServerInterceptor)` - Sets the unary interceptors for the gRPC server
- `WithGRPCStreamInterceptors(interceptors ...grpc.StreamServerInterceptor)` - Sets the stream interceptors for the gRPC server
- `WithDeadlines(policy DeadlinePolicy)` - Sets server-owned gRPC deadlines for unary calls
- `WithGatewayMuxOptions(options ...runtime.ServeMuxOption)` - Sets the ServeMux options for the gateway server
- `WithHTTPMiddleware(middleware ...func(http.Handler) http.Handler)` - Adds middlewares around everything the gateway serves, see [HTTP middlewares](#http-middlewares)
- `WithGatewayCORS(options cors.Options)` - Enables CORS with the specified options for the gateway; without it no CORS headers are sent, and a zero `cors.Options{}` allows every origin

The other list options above, and `WithServices`, replace whatever an earlier call set.
`WithHTTPMiddleware`, `WithAdditionalServices`, `WithAdditionalGRPCServerOptions`,
`WithAdditionalGRPCUnaryInterceptors`, `WithAdditionalGRPCStreamInterceptors`
and `WithAdditionalGatewayMuxOptions` append instead.

### Classified errors

Define reusable errors in `errx` and install `server.WithErrorMapper` to expose
their public messages and structured details from unary and streaming calls.

```go
import (
	"time"

	"github.com/legrch/netgex/errx"
	"github.com/legrch/netgex/server"
)

var errBusy = errx.Define(errx.Unavailable, "orders.api", "queue_busy", "queue is busy",
	errx.Fields("queue"), errx.Retry(time.Second))

func queueError(cause error) error {
	return errBusy.Cause(cause).With("queue", "orders")
}

func newServer() *server.Server {
	return server.NewServer(server.WithErrorMapper(server.ErrorMapperConfig{}))
}
```

The mapper sends `ErrorInfo` and the declared `RetryInfo`. The gateway
includes those details in its default gRPC status JSON. Use
`ErrorMapperConfig.Log` to inspect the original error and discarded metadata
keys. The callback receives the original error, which may contain private
information. It is called for errors the mapper translates: classified errors,
neutral-method errors, multi-cause errors, context errors and the Internal
fallback. A valid outermost `GRPCStatus()` and a nil error bypass it, except a
`*connect.Error` with a cause that came through `transports/grpc`. For a
classified occurrence, the discarded keys are included; other errors have no
discarded keys. A panic in the callback is caught and reported through the
server logger, and does not change the mapped status.

An error with several causes, such as one made by `errors.Join`, answers
`Unavailable` whatever its causes are. With `ErrorMapperConfig.InspectJoined` it is
answered like an unclassified error with one cause: `Unavailable` when one of them
is a context error, `Internal` otherwise. This is about classified errors inside its
branches. One that wraps the several causes answers for all of them, with or without
the setting: `errBusy.Cause(errors.Join(a, b))` is `errBusy`.

A definition can do more than `Define` alone:

```go
var api = errx.NewScope("orders.api")

var (
	errBusy   = api.Define(errx.Unavailable, "queue_busy", "queue is busy", errx.Retry(time.Second))
	errDenied = errx.New(errx.Forbidden, "access denied", errx.Text("orders: device revoked"))
	errBulk   = errBusy.Derive(errx.Message("bulk queue is busy"), errx.Text("orders: bulk queue busy"))
)
```

- `errx.NewScope` binds a domain, so a module states it once. A definition in
  another domain calls `errx.Define` directly.
- `errx.New` declares a definition without a domain or reason: the mapper
  sends its code and public message and no `ErrorInfo`, plus a `RetryInfo` if
  it declares `errx.Retry`. It takes no `errx.Fields`, because metadata
  travels only in `ErrorInfo`.
- `errx.Text` sets what `Error()` returns, for logs and wrapping. Without it
  `Error()` is the public message. The text stays private only where a
  boundary sends `Message()` instead of `Error()`: the error mapper does, but
  a server without `WithErrorMapper` lets gRPC send `Error()`, and so the
  text, to the client as an `Unknown` status.
- `Def.Derive` declares a definition that keeps the parent's kind, domain and
  reason, and may change the public message with `errx.Message` (valid only
  in `Derive`), the text and the retry delay, and add fields. `errors.Is`
  matches a derived definition, and its occurrences, to the parent and every
  ancestor above it; a parent does not match its child. Check membership of a
  family with `errors.Is`.

`errors.As` into `*errx.Def` finds a definition that is wrapped itself, such as
`fmt.Errorf("load: %w", errBulk)`, and returns the derived definition, not its
parent. An occurrence made with `Cause` or `With` unwraps to its cause, not to
its definition, so find it with `errors.As` into `*errx.Error`:

```go
var failure *errx.Error // an occurrence: errBusy.Cause(err) or errBulk.With(...)
if errors.As(err, &failure) {
	slog.Info("classified failure", "kind", failure.Kind(), "reason", failure.Reason())
}
if errors.Is(err, errBusy) { // errBusy, errBulk and their occurrences
	return retryLater()
}
```

`errors.As` also looks into the branches of an error with several causes, which
the mapper does not. To find a classified error by the mapper's rule, use
`errx.Find(err)`. It is steps 3 and 4 of the order below: the mapper first
preserves an outermost `GRPCStatus()` and answers for neutral methods, and
`Find` knows neither.

`server.ErrorStatus(ctx, err)` returns the status the mapper produces for an
error from a method that is not neutral, without a server and without calling
`Log`. The mapper calls the same function, so a unit test can pin the bytes the
mapper produces for an error. The client receives that status, with one
exception: an outermost `GRPCStatus()` with the code OK passes the mapper
unchanged, but the call returned an error, so the built-in recovery answers it
`Unknown` (with `WithRecovery(false)` gRPC picks the failure code itself).
`ErrorStatus` does not know `InspectJoined`: with that setting, test the answer to
an error with several causes through a server.

Mapping follows this order:

1. A non-nil status from the outermost error's `GRPCStatus()` is preserved,
   even when that error has a cause.
2. A method listed in `NeutralMethods` maps other errors to `Unavailable`.
3. The first classified `errx` error on a single-cause chain is mapped to its
   gRPC code and public details. This wins over the caller's context state.
4. Encountering a multi-cause error maps to neutral `Unavailable`; a
   classified error inside its branches does not select the result. With
   `InspectJoined` this step is left out, and steps 5 to 7 answer.
5. An ended caller deadline maps to `DeadlineExceeded`; a canceled caller maps
   to `Canceled`.
6. An inner error wrapping `context.Canceled` or
   `context.DeadlineExceeded`, while the caller context is live, maps to
   `Unavailable`.
7. Any other error maps to `Internal`.

The mapper wraps telemetry and application interceptors. Errors returned by
`WithGRPCUnaryInterceptors` and `WithGRPCStreamInterceptors` flow back through
the mapper after telemetry has observed the call, so telemetry records the
mapped status. `grpc.ChainUnaryInterceptor` and
`grpc.ChainStreamInterceptor` passed through `WithGRPCServerOptions` also
run inside the mapper, but before telemetry: when they call the next
interceptor, telemetry records the mapped result; if they reject a call before
that point, no telemetry interceptor runs. With `WithRecovery(false)`, the
mapper provides its own report scope so telemetry still records the mapped
status when it runs. A standalone `grpc.UnaryInterceptor` or
`grpc.StreamInterceptor` passed through `WithGRPCServerOptions` sits outside
the netgex chain: it sees the mapped status and can still use `errors.Is` and
`errors.As` to inspect the original error, but an error it changes afterwards
is not mapped or reported by the inner chain.

The mapper does not install a deadline policy. If an inner server budget fires
while the incoming caller context is still live, the deadline error maps to
`Unavailable`, which the gateway answers as HTTP 503. If the caller's own
deadline has ended, the mapper returns `DeadlineExceeded`.

Reasons match `^[A-Za-z][A-Za-z0-9_]{0,62}$`. [AIP-193](https://google.aip.dev/193)
recommends `UPPER_SNAKE_CASE`; lowercase reasons remain accepted to preserve
existing wire contracts. Metadata keys match
`^[a-z][a-zA-Z0-9_]{1,63}$`: they start with a lowercase letter and contain
2–64 ASCII letters, digits or underscores. Retry delays may be zero or
positive; a negative delay panics while `Define` applies the option. Keep
causes and sensitive data out of public messages and metadata.

### Refusals

`refusal` makes a gRPC status with one `ErrorInfo`, in the domain the program names once.
`Rules` answers for the errors of a module: the first rule that matches gives the code, the
reason and the metadata, and the message is the reason in words, so the cause stays private.
A canceled context comes before the rules, a deadline after them, and anything else is
`Internal`.

```go
const api refusal.Domain = "shop.example"

var invoices = api.Rules(refusal.Rule{
	Cause: errNoInvoice, Code: codes.NotFound, Reason: "no_such_invoice",
	Metadata: refusal.FieldOf("invoiceId"),
})

func (s *Service) Invoice(ctx context.Context, req *pb.InvoiceRequest) (*pb.Invoice, error) {
	if req.GetInvoiceId() == "" {
		return nil, api.InvalidArgument("invoiceId", "an invoice has an id")
	}
	invoice, err := s.store.Invoice(ctx, req.GetInvoiceId())
	return invoice, invoices.Error(err)
}
```

### A main for programs

`command.Main` gives a program a context that SIGINT and SIGTERM cancel. It returns when the
program returns nil; otherwise it writes `name: error` as one line to stderr and exits with 1.
A second signal ends the process at once.

```go
func main() {
	command.Main("orders", func(ctx context.Context) error {
		return server.NewServer(server.WithServices(orders)).Run(ctx)
	})
}
```

### One method on several transports

A method written once can serve a pipe, a command line, an assistant, a schedule
and a test through the same interceptors. The registry is `connect.Server` of
[connect-go v2](https://github.com/connectrpc/connect-go), and
`protoc-gen-connect-go` generates the registration. This does not change
`server.Server`; the two can run side by side.

```go
srv := connect.NewServer( // the first interceptor is the outermost
	recovery.New(logPanic), // a panic of anything below
	observe.New(logCall),   // every call once, refused ones too
	recovery.New(logPanic), // so that observe sees a panic of what follows
	deadlines,              // from deadline.New(policy), it sends the response
	auth, access,           // your own
)
billingv1connect.RegisterBillingHandler(srv, billing)

methods, err := rpc.Bind(srv, rpc.Command, billingv1connect.BillingShowPlanProcedure)
if err != nil {
	return err // names the method that is missing, streaming, unnamed or named twice
}
commands, err := cli.New(methods)
if err != nil {
	return err
}
os.Exit(commands.Run(ctx, os.Args[1:], os.Stdout, os.Stderr))
```

- A method opens on a transport only when the contract names it there and the
  application lists it. `rpc.Command` reads the name in an option of netgex, see below,
  and a function of your own can read it from anywhere in the method's descriptor.
- `Method.CallJSON` calls a method with a protobuf JSON request, for a program
  with its own message loop such as JSON-RPC over a pipe. `rpc.IsInvalidParams`
  tells that the JSON was not a request and the method did not run.
- `Method.Call` takes a decoder of your own instead. Until it has returned nil the
  method has not started, so a loop can tell a call that was refused or cancelled
  before the method from one with an unknown outcome. Record that in the decoder and
  not by the error: a call whose context ended before is not decoded at all.
  [This test](tests/integration/jsonrpc/jsonrpc_test.go) is such a loop.
- The error of the method comes back unchanged, and `errx.Find` tells whether the
  application classified it. Nothing here repeats a call. Whether an action took
  effect is for the application to say: after an error it did not classify, such
  as a deadline, treat the outcome as unknown.
- Interceptors run before the request is decoded, so a refused caller learns
  nothing about its request.
- The interceptors in `interceptors/` are optional, and `rpc` installs none of
  them: without `recovery` a panic ends the process. They keep no log and no
  metric of their own. The functions you pass get the original error, whose text
  is private.
- The name of a command is the key of the map given to `cli.New`. For a contract with
  dotted names, let the function given to `rpc.Bind` return
  `strings.ReplaceAll(name, ".", " ")`: `chat.read` becomes the command `chat read`.
- In `cli` a field of the request is a flag, and the flag of a repeated field is given
  once for each element. A `Timestamp` is in RFC 3339 and a `Duration` like `1h30m`.
  Messages, maps, bytes and members of a oneof come with the whole request in protobuf
  JSON, at most 4 MiB, as `--request-file FILE`; the help of the command lists such
  fields. It does not mix with other flags.
- Other processes can see a command line, and a shell keeps it. Give a password or a
  token with `--request-file -`, which reads stdin, and call
  `commands.RunWithInput(ctx, args, os.Stdin, os.Stdout, os.Stderr)`: `Run` has no
  stdin. What `cli` says about wrong JSON has its line and none
  of its text.
- `cli.NewMethods` takes methods of your own beside those of `rpc.Bind`, such as a
  client of a program that already runs and owns the state. `cli.Method` is the
  descriptor and `Call`.
- `cli` exits with 0 for success, 1 for a failure and 64 for a wrong command line or
  request, when no method ran. It does not use 2, the exit code of a Go program that
  panics. `ExitCode` gives failures codes of your own, see below.
  When the reader of stdout may leave early, call `signal.Notify` for `SIGPIPE`:
  otherwise the signal ends the process before it can say that the result was lost.

A script has to tell a refusal from an outcome that is unknown, after which it must not
repeat the command:

```go
commands.ExitCode = func(err error, started bool) int {
	_, classified := errx.Find(err)
	switch {
	case errors.Is(err, cli.ErrNotWritten):
		return 70 // it succeeded, and the answer was lost
	case started && !classified:
		return 75 // it may have taken effect
	}
	return cli.Failed
}
```

A contract may tell a refusal in a field of its response instead of an error. `AnswerCode`
chooses the exit code of such a response, and without it that is 0. It is asked before
the response is written, so the code of a refusal stands when the response is lost. A lost
response never exits with 0: one that was a success goes to `ExitCode` as `cli.ErrNotWritten`.

The contract says how a method opens with options of netgex, one for each way in, beside `google.api.http`:

```proto
import "netgex/api/annotations.proto";

// An ordinary method needs none of them.
rpc GetPlan(GetPlanRequest) returns (GetPlanResponse) {
  option (google.api.http) = {get: "/v1/plan"};
}
// For your own services only.
rpc CloseAccount(CloseAccountRequest) returns (CloseAccountResponse) {
  option (netgex.api.internal) = {};
}
// For your own services, and a command of an operator.
rpc ShowPlan(ShowPlanRequest) returns (ShowPlanResponse) {
  option (netgex.api.internal) = {};
  option (netgex.api.cli) = {command: "plan show", summary: "Shows the plan of an account"};
}
// For your own services, and a scheduled job.
rpc Reconcile(ReconcileRequest) returns (ReconcileResponse) {
  option (netgex.api.internal) = {};
  option (netgex.api.schedule) = {};
}
// A tool of an assistant.
rpc ListInvoices(ListInvoicesRequest) returns (ListInvoicesResponse) {
  option (netgex.api.mcp) = {name: "list_invoices"};
}
```

```go
if err := rpc.CheckOptions(srv); err != nil { // once, when the services are registered
	return err // names the method whose options contradict each other
}
methods, err := rpc.Bind(srv, rpc.Command, billingv1connect.BillingShowPlanProcedure) // rpc.Tool for mcp
```

- The file is in `proto/` of this module: add `$(go list -m -f '{{.Dir}}' github.com/legrch/netgex)/proto`
  to the paths of the compiler, or copy the file with its directories.
- An option counts when it is there, also when it is empty. `transports/cli`, `transports/schedule` and
  `transports/mcp` refuse a method that has options of netgex and not theirs, whatever name the function given to
  `rpc.Bind` returns. A method with none of them opens wherever the application puts it, under the name it gives.
- gRPC has no option: every method of a registered service is on the gRPC server. Whether a program starts one, and on
  which address, is its configuration and not its contract. HTTP is only `google.api.http`.
- An internal method is never for an application or a person outside, so it cannot have `google.api.http` or
  `netgex.api.mcp`. A command and a schedule are fine: an operator and a timer are yours.
- **Netgex does not know who calls, and `internal` alone keeps nobody out.** A server that opens internal methods on a
  network has to refuse callers that are not its own services. Do it in the interceptor that checks access:
  `rpc.IsInternal` tells from the descriptor of a method whether it is one.
- `rpc.CheckOptions` also refuses two methods with the same command or the same tool. It sees the methods of one
  `connect.Server`, and not a path in a separate file for grpc-gateway.
- For a transport of your own, such as a JSON-RPC loop over `Method.CallJSON`, give `rpc.Bind` a function of your own,
  and refuse a method that `rpc.IsInternal` when strangers can call.

A program with commands of its own puts them in a table, and one entry can hold the
methods. For an unknown command `Dispatch` prints nothing and returns 0 and false, so
the usage and its exit code are yours:

```go
table, err := command.New( // fails for a name that comes twice
	command.Command{Name: "serve", Run: serve},
	command.Command{Name: "plan", Run: func(args []string, in io.ReadCloser, out io.WriteCloser, diagnostics io.Writer) int {
		return commands().RunWithInput(ctx, append([]string{"plan"}, args...), in, out, diagnostics)
	}},
)
if err != nil {
	return err
}
code, found := table.Dispatch(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
if !found {
	fmt.Fprintln(os.Stderr, "usage: app serve | plan")
	code = cli.Usage
}
os.Exit(code)
```

`transports/grpc` serves whole services of the same server on gRPC, and through
grpc-gateway on HTTP. Call it where you register a service with gRPC:

```go
func (b Billing) RegisterGRPC(s *grpc.Server) {
	if err := netgexgrpc.Register(s, b.srv, netgexgrpc.Service{Name: "billing.v1.Billing", Implementation: b.api}); err != nil {
		panic(err) // names the method that is missing or streams
	}
}
```

- For gRPC nothing else changes. The interceptors of the gRPC server, the error
  mapper among them, run around the chain and get the typed request and the
  original error. A `*connect.Error` comes to them as a gRPC status around it, so
  look for it with `errors.As`; one from a call to another service keeps its text
  from the caller. Install a policy there or on the `connect.Server`, not on both:
  it would run twice.
- `grpc.SetHeader` and `grpc.SetTrailer` work in a method as before, but fail when
  another transport calls it. A method on several transports sets the headers of
  `connect.CallInfoForServerContext(ctx)` instead; gRPC sends them on success, and
  a transport without headers drops them.
- A service with a streaming method is refused. Register it with gRPC directly.
- Every method of the service is served, those with the option `netgex.api.internal` included. Neither `Register` nor
  `server.Server` accepts a method whose options contradict each other.
- A `connect.Server` that you serve with `connecthttp` opens every method registered on it, and no option is looked at.
  Give the network and the modules a `connect.Server` each, and register on the first only what the network may call.
- Change `RegisterGRPC` on the type you register today, or embed that concrete type
  and replace the method. Do not wrap it as `struct{ service.Registrar }`: Go gives
  the wrapper only the methods of that interface, and whatever else your
  application asks a registrar for, such as access rules, is silently gone.
- Before the server starts, compare such rules with the methods in
  `grpc.Server.GetServiceInfo()` and do not start when one has no rule. The example
  of `grpc.Register` shows both.
- Create the implementation once, and pass that instance to the `connect.Server` and
  to `Implementation`.

`transports/mcp` offers methods to assistants through the
[official MCP SDK](https://github.com/modelcontextprotocol/go-sdk). You create
the SDK's server and choose its connection, stdio or HTTP:

```go
err := mcp.Add(server, methods, map[string]mcp.Tool{
	"get_plan": {
		Description: "Shows the plan of the signed-in account.",
		Output:      []string{"plan", "seats"}, // nothing else leaves the process
		Session: func(ctx context.Context, req *sdk.CallToolRequest) context.Context {
			if req.Extra == nil || req.Extra.TokenInfo == nil {
				return ctx // no account, so the access interceptor refuses
			}
			return withAccount(ctx, req.Extra.TokenInfo.UserID)
		},
	},
}, logPanic)
```

- Over HTTP, put `auth.RequireBearerToken` of the SDK in front of its handler: it
  verifies the token on every request and fills `TokenInfo`. Over stdio there is
  no token, and the caller is the account the process was started for.
- An assistant signs its user in by itself when the refusal says where. Serve
  `auth.ProtectedResourceMetadataHandler` with your authorization server, and give its
  address to `auth.RequireBearerToken` as `ResourceMetadataURL`. The verifier has to
  check that the token was issued for the address of these tools, and not only that it
  is valid: a token of your application, or of another service of the same authorization
  server, is not one for the assistant. Name the scopes that the tools need in the
  `Scopes` of `auth.RequireBearerToken` as well, and fill those of `TokenInfo` from the
  token: the metadata only announces them. `tests/integration/mcp` has it all in one
  file, with an authorization server that is made for the test.
- A name that the SDK's server already has is replaced without an error, by a second
  `mcp.Add` as well. When several modules offer tools, collect them first, refuse a name
  that comes twice, and call `mcp.Add` once.
- `Output` takes plain fields and a single `google.protobuf.Timestamp`, sent as an
  RFC 3339 string in UTC and left out when it is not set. Copy what you need from any
  other message into fields of the response.
- Take the caller from the process or from a verified token, never from an
  argument: the assistant writes the arguments. Check access in an interceptor or
  in the method, as for any other transport.
- A tool is marked read-only when its method declares `idempotency_level =
  NO_SIDE_EFFECTS`. That is a hint. If a tool must not write, give it a method
  that does not write.
- `Session` runs on every call that reaches the tool, also when the arguments or an
  interceptor then refuse it. The token check of an HTTP handler runs before that,
  on every request. Looking up a session often updates the time it was last seen,
  so test a read-only tool by counting attempts to write in the whole request,
  accepted and refused, not only in the method.

`transports/schedule` runs a method as a [scheduled job](#scheduled-jobs):

```go
run, err := schedule.Func(methods["reconcile"], &billingv1.ReconcileRequest{Limit: 100})
if err != nil {
	return err
}
err = jobs.AddJob(scheduler.Job{Name: "reconcile", Schedule: scheduler.Every(time.Minute), Fn: run})
```

- The interval, the timeout, the lock and the audit stay with the scheduler. The job
  adds only the call, with the same request on every run.
- Nobody is signed in. An interceptor that checks access finds `schedule.Protocol` in
  `connect.CallInfo` and decides which methods the schedule may call.
- The lock of a job covers the call. An interceptor that returns before the method does
  leaves the method running after the lock is released, and the next run may overlap
  it. `interceptors/deadline` waits; one that does not needs a method that is safe to
  overlap.
- `transports/grpc` opens a whole service. Put methods that only the schedule may
  call in a service of their own, and do not register it there.
- A loop that claims items from a queue is not a call with a request: use
  `scheduler.Poll` for it.

`transports/inproc` is **deprecated**: let a module hold the server of the other module, as the interface that is
generated for its service, and call it directly. Such a call runs no interceptors and copies no messages. The package
lets one module call another through its contract, in the transaction of the caller:

```go
transport := &inproc.Transport{} // the clients come first, and it opens last
client := connect.NewClient(transport)
billing := billing.New(ordersv1connect.NewOrdersClient(client)) // the two call each other
orders := orders.New(billingv1connect.NewBillingClient(client))

modules := connect.NewServer(recovery.New(logPanic), observe.New(logCall)) // a chain of its own
billingv1connect.RegisterBillingHandler(modules, billing)                 // the instances the network has
ordersv1connect.RegisterOrdersHandler(modules, orders)

methods, err := rpc.Bind(modules, fullName, // any function that gives each method a name of its own
	billingv1connect.BillingChargeProcedure, ordersv1connect.OrdersDescribeProcedure)
if err != nil {
	return err
}
if err := transport.Open(methods); err != nil {
	return err
}
```

- The method runs on the goroutine of the caller and with its context, so it finds the transaction there, and the call
  has ended when it returns. An interceptor that gives up on a method and returns first breaks that, as does a
  goroutine that the method starts: use neither here. `interceptors/deadline` waits.
- Any unary method opens, whatever the options of its contract. To refuse a call without a transaction, check the
  context in an interceptor of `modules`.
- `errors.Is`, `errors.As` and `errx.Find` see the error of the method through the generated client. Compare with
  `errors.Is` and not with `==`: `connect.Client` puts every error into `errors.Join`.
- `inproc.NotStarted(err)` says that the method did not start: the context had ended, an interceptor
  refused, or the method or the transport is not open. After any other error it may have taken effect, also when the error is
  `context.Canceled`. In a transaction, roll back either way.
  Ask right where the call was made: a function that makes two calls and returns the error of the second one hides that
  the first took effect.
- The request and the response are copied, so neither module can change what the other holds. A call costs about
  a microsecond.
- Authentication belongs to the transports of the network, and the rules about who owns what to the application, so
  neither is here. When you share one `connect.Server` with the network instead, an interceptor finds
  `inproc.Protocol` in `connect.CallInfo`.
- `Open` works once, and a call before it fails at once. Open the transport before the program serves anything.

`transports/stream` serves unary methods over one stream of bytes, for a program that has no port: a parent
process talks to it over stdin and stdout. It has the client as well:

```go
server, err := stream.New(methods, version)
if err != nil {
	return err
}
return server.Serve(ctx, os.Stdin, os.Stdout) // nothing else may write to stdout
```

```go
client, err := stream.NewClient(ctx, childStdout, childStdin, version) // the pipes of the process
if err != nil {
	return err
}
defer client.Close()
err = client.Call(ctx, "describe", request, response)
if errors.Is(err, stream.ErrOutcomeUnknown) {
	// it was sent and no answer came: do not repeat it blindly
}
```

- The wire is fixed and written in the documentation of the package. Both sides need the same version of the
  application, or the handshake refuses.
- A call that failed with `stream.ErrNotStarted` had no effect. One with `stream.ErrOutcomeUnknown` may have had
  one: no answer came, the server itself made the error after the method began (a panic, an unclassified error, a
  deadline, an answer too long), or the response cannot be read. A refusal that the method answered matches neither,
  and `errx.Find` classifies it.
- Calls run side by side. `stream.WithMode` makes a method run in order, or alone.
- Nobody is signed in: whoever holds the stream may call every method it serves, methods marked internal included
  (`rpc.IsInternal`). An interceptor finds `stream.Protocol` in `connect.CallInfo`.
- At the end of the stream `Serve` lets the running calls finish and writes their answers within
  `stream.WithDrainTimeout`. When it writes to an `*os.File`, such as `os.Stdout`, it has `SIGPIPE` notified while
  it runs, so a peer that has gone fails the write instead of ending the program. Children do not inherit that.
- An inherited stdin does not end a read that it blocks, so after its context ends `Serve` returns and leaves that
  read behind. End the program then.

`transports/socket` serves the same `stream.Server` on a Unix socket, for local processes of one user that call a
program which has no port:

```go
listener, err := socket.Listen(filepath.Join(dir, "socket")) // dir is private: mode 0700, of the current user
if err != nil {
	return err
}
return listener.Serve(ctx, server) // until ctx ends
```

```go
conn, err := socket.Dial(ctx, path)
if err != nil {
	return err
}
client, err := stream.NewClient(ctx, conn, conn, version)
```

- Other users cannot connect: the directory is closed to them, and both sides check the user of the peer. Another
  program of the same user may connect and call every method served. The directories above the private one are not
  checked: choose a path in which no other user can rename them.
- `Listen` never removes what is at the path: it fails with `fs.ErrExist`. A program that may have crashed makes a
  new directory with `os.MkdirTemp` at each start.
- A `Listener` serves 32 connections at once, or as many as `socket.WithMaxConnections` says. The limits and modes of
  the `stream.Server` are of each connection alone.
- At the end of the context `Serve` removes the socket, drains every connection and returns.
- It works on macOS and Linux.

### Trailers over HTTP

A client that sends `TE: trailers` gets the trailers of the call as
`Grpc-Trailer-<key>`. `grpc-status-details-bin` is left out: the body carries the
details of an error, and the gateway writes the bytes of a binary trailer as they
are, which breaks the response. The same holds for a binary trailer of your own:
do not send one to HTTP clients, or choose the trailers with
`runtime.WithOutgoingTrailerMatcher` in `WithGatewayMuxOptions`, which replaces
this rule.

### HTTP middlewares

```go
server.WithHTTPMiddleware(
	httpx.Recover(func(r *http.Request, value any, stack []byte) {
		logger.ErrorContext(r.Context(), "http handler panicked", "value", value, "stack", string(stack))
	}),
	httpx.LimitBody(1<<20),
	httpx.HeadAsGet,
)
```

- `httpx.Recover` answers 500 when a handler that runs in the gateway itself panics, and
  reports it. The recovery of gRPC calls does not see such a panic. When a part of the
  response was sent it closes the connection, so that nobody takes the part for the whole.
- `httpx.LimitBody` bounds the body of a request, and `httpx.LimitBodyFunc` has a bound
  for each path. It is there before grpc-gateway, which reads a form of up to 10 MiB
  before its own middlewares run. `WithHTTPTimeouts` bounds the time.
- `httpx.HeadAsGet` answers HEAD where there is a GET, instead of 501.

The first middleware is outermost, and CORS is around all of them.

The gateway itself answers `/health`, so a method with that path is never reached. It also
redirects a path with `//` in it to the clean one: send a path parameter that has slashes
of its own, such as an address, with `%2F` in their place.

### gRPC deadlines

Use `WithDeadlines` to set a unary default and override it by full gRPC method
name:

```go
server.WithDeadlines(server.DeadlinePolicy{
    Unary: 5 * time.Second,
    Methods: map[string]time.Duration{
        "/example.v1.Documents/Get": 2 * time.Second,
        "/example.v1.Documents/Export": 0,
    },
})
```

The example sets a five-second unary default, a two-second deadline for `Get`,
and no server deadline for `Export`. Streaming calls get no server deadline
from this policy: applying a budget to the transport context through a tap
handler is planned separately. An earlier client deadline still applies.
`WithDeadlines` copies the overrides, and `Run` rejects negative durations
before starting the server.

The budget starts when the deadline interceptor is entered and works by
cooperative cancellation: handlers see the bounded context end, and the server
judges the result when the chain returns. A call whose server budget fired
answers `DeadlineExceeded`, whatever the handler returned after it. A caller
that needs a bound on response time sets its own deadline. With `KeepStatus` an
error that is itself a gRPC status is kept, so a deliberate `Unavailable` with a
retry delay still reaches the caller. With `KeepAnswer` a response returned
without an error is delivered although the budget has fired: the work is done, and
the response may hold the only copy of what it made, such as a secret.

The policy runs after outer recovery and request logging, before application
interceptors in the gRPC chain. A single `grpc.UnaryInterceptor` or
`grpc.StreamInterceptor` passed as a server option still runs outside the chain.
For unary calls, interceptors and handlers in the chain receive the bounded
context and can use its cancellation to stop work.

### Rate limits

`ratelimit` answers whether something may happen now for a key, such as the address or
the account of a caller. The method decides what to count and what to refuse with:

```go
limiter, err := ratelimit.New(ratelimit.Config{
	Key:   ratelimit.Rate{Events: 10, Per: time.Minute, Burst: 5}, // for each caller
	Total: ratelimit.PerMinute(300),                               // for all of them, optional
})

if !limiter.Allow(key) {
	return nil, errTooOften
}
```

`Take` also says which limit refused and when to come back. A refused event uses
nothing. The number of keys in memory is bounded: a key is remembered only until its limit is whole
again, and while `MaxKeys` of them are not, a new key is refused. Each replica counts
for itself, so several allow several times the limit.
### The address of a client

A limit on callers without an account needs to know where a call came from, and most
of what a request says about that is written by the caller. `WithClientAddress` finds
it once and puts it in the context of every call:

```go
server.WithClientAddress(clientaddr.Forwarded(1)) // one proxy in front of the gateway

func (s *Service) SignUp(ctx context.Context, req *pb.SignUpRequest) (*pb.SignUpResponse, error) {
	if !s.limiter.Allow(clientaddr.Key(ctx)) {
```

- `clientaddr.Forwarded(n)` believes the entries that `n` proxies of yours have added to
  `X-Forwarded-For`, and nothing before them. `Forwarded(0)` is for a gateway that
  clients reach directly.
- `clientaddr.Header(name)` reads a header that your proxy sets itself, such as
  `Fly-Client-IP`. Every request must come through that proxy.
- For anything else, such as two proxies in a row where only one proves itself, write
  the function: it gets the HTTP request and may use `clientaddr.Parse`.

A direct gRPC call has the address of the other end of its connection, and its metadata
is not believed. When the address cannot be found, `FromContext` says so, and `Key`
returns one key for all such calls, not that of the gateway. `Key` counts an IPv6
client by its /64 network, as one subscriber has all the addresses in it.

### Panics, health and shutdown

A panic in a gRPC call, in a handler or an interceptor, is answered with
`codes.Internal`, logged with its value and stack and counted in
`netgex_grpc_panics_total`. Alert on that counter: the process no longer restarts
on such a bug. Keep secrets and personal data out of panic values. A
`grpc.UnaryInterceptor` or `grpc.StreamInterceptor` passed as a server option runs
outside both recovery and request logging; use the interceptor options instead.

What recovery does not cover: goroutines a handler starts, and the decoding of
requests and encoding of responses, which gRPC does outside the handler. A panic
there still ends the process.

The built-in recovery sits next to the handler, so an interceptor of your own
that recovers or reports panics, such as go-grpc-middleware recovery sending to
Sentry, never sees a handler panic: it gets the `codes.Internal` error. To report
panics, pass `WithPanicHandler`; it is called once for every panic the recovery
catches, before the caller gets its answer:

```go
server.WithPanicHandler(func(ctx context.Context, method string, p any) {
	// p may hold secrets or personal data: send its type, not its text. The
	// handler runs on the panicking goroutine, so debug.Stack() is the panic's.
	sentry.CaptureMessage(fmt.Sprintf("panic in %s: %T\n%s", method, p, debug.Stack()))
})
```

`WithRecovery(false)` restores the flow of earlier versions: nothing recovers for
you, and an interceptor of your own sees the panic. Without one, the process ends.

When the server starts to stop, the gRPC health service turns `NOT_SERVING`,
then the context given to every process is canceled. The gateway drains first,
then the gRPC server, each for up to `CLOSE_TIMEOUT`, and whatever is left is
closed, except a connection that an HTTP handler has hijacked, such as a WebSocket: its
handler has to end it. Then the processes from `WithProcesses` stop, in the reverse order they were
given, then the telemetry service, which sends what they recorded while they drained. The metrics and
pprof servers stop last, so that metrics can be scraped and a profile taken while the application drains.
Every process is stopped with a context of its own that allows `CLOSE_TIMEOUT`,
so a slow drain does not leave it an expired one. Give the platform's kill timeout room for the worst case, about
(N + 1) x `CLOSE_TIMEOUT` plus two seconds for each process, where N is the number
of processes (the gateway, the gRPC server, the metrics server, pprof, telemetry
and your own): each is stopped with its own `CLOSE_TIMEOUT`, and `Run` holds every
`Shutdown` to that budget plus two seconds, one of which the gRPC server uses for
its forced stop. A `Shutdown` that is still running then is abandoned and reported
(`server.ErrShutdownTimeout`), so the budget does not depend on a process
respecting its context. Finally `Run` waits up to one more `CLOSE_TIMEOUT` for the
processes' `Run` functions to return (one second after a gRPC stop that did not
complete), and returns `server.ErrProcessStillRunning` for each that has not. A `Run`
that ends its goroutine with `runtime.Goexit` while the server is running fails it with
`server.ErrRunDidNotReturn`; once the server has begun to stop, or the context given
to `Run` has ended, it counts as having returned and nothing is reported.
Most shutdowns take a fraction of that.

For unary calls, the interceptor chain, outermost first, is: recovery, request
logging, the optional error mapper, the unary deadline policy if set, any
caller-supplied `grpc.Chain...` interceptors, telemetry, recovery, interceptors
from the netgex options, recovery again next to the handler, the handler.
Streaming calls have the same layers without the deadline policy. Telemetry is
ahead of interceptors from the netgex options, so a call one of them rejects is
still traced and counted, and so is one that panics: the recovery below telemetry
turns that panic into `codes.Internal` there. A panic is counted and logged once,
where it is first recovered. The recoveries before your interceptors only recover
panics, and do not look at the error. The outer one reads the final error of the
call once, with grpc-go's own `status.FromError` and, for an error that is not a
status, `status.FromContextError`, and tells request logging and telemetry what it
found, so the code on the wire, in the log and in the metrics are one. An error
that panics when it is read is answered
`codes.Internal` and counted once, whether request logging is on or off. A
chain that wraps itself is a bug of the application, for grpc-go as well; netgex
guards only against panics. With `WithRecovery(false)` there is no outer
recovery. Without an error mapper, logging and telemetry read the error
themselves; when the mapper is enabled, its report scope lets telemetry finish
with the mapped status.

The gateway registers its handlers (`RegisterHTTP` of each service) in `Run`,
after the gRPC server has signaled that it serves (immediately before `Serve`), so
a registrar may call it: with a dial and a readiness check or a call with a
deadline, for one. If a registrar fails, `Run` returns its error.

The OpenTelemetry providers and the default logger become process-wide at the
start of `Run`, once every process is prepared and the addresses are bound, and
before any process runs: a worker that takes a tracer or an instrument from
`otel` when it starts gets this server's. A context that is canceled by then
rolls the start back and runs nothing. netgex installs one tracer provider, one
meter provider and one propagator of its own into the OpenTelemetry globals, once
per process, and swaps what they delegate to: the providers of the server that
published last. When a server stops, before its providers do, it retires its
delegate and the previous live one comes back, so a failed start or a server that
stops first does not take the providers of a server that runs. With none left they
hand out tracers, meters and a propagator that do nothing, also to what was handed
out before. A stop writes no global: what the application sets after the first
server published stays as it is, and the default logger is never touched on the
way out. A tracer or meter taken with
`otel.Tracer` or `otel.Meter`, at package level or later, also while no server runs,
follows the current delegate; an instrument stays with the meter provider that was
current when it was created, and records nothing once that has stopped. The workers
of a server therefore get the delegate of whichever server of the process published
last, which is the intended model. The
providers behind `otel.GetTracerProvider()` and `otel.GetMeterProvider()` are
netgex's types, which forward `ForceFlush` to the current provider; the default
logger is the application's own handler with the service attributes. An error
handler of OpenTelemetry that calls `otel.Meter` can deadlock OpenTelemetry's own
setter when a buffered invalid instrument is reported; that stays inside
OpenTelemetry, and no lock of netgex is held while it does: another server that
needs that global waits for it until its context ends. The same hand-over
of the instruments taken before any provider was set happens once: if the error
handler, or a log handler behind it, panics or exits during it, the instruments
still waiting stay disconnected, and the handler is the place to fix that.

What netgex guards: a panic in a log handler it calls (the record is dropped), in the
`Error`, `Unwrap` or `GRPCStatus` method of an error it reads, and in `PreRun` (the
processes prepared before it are stopped, the addresses released, and the panic goes
on to the caller of `Run`). What it does not guard, and what ends the program as in
1.2.0: a panic in `Process.Run` or `Process.Shutdown`, in a `RegisterHTTP` registrar
(it runs inside the gateway's `Run`), or in the OpenTelemetry error handler on a
goroutine of the SDK, so they end the program as a panic in any goroutine of the Go
runtime does. Handlers must return: one that blocks for good holds up the step
that called it, and netgex puts no time limit on a log call. `runtime.Goexit` cannot be
intercepted in Go: a log handler, error method or process that ends a goroutine of
netgex's with it is unsupported, and resources may not be released. `LOG_LEVEL` is applied to the
default logger at the start of `Run`. Installing once has consequences: a provider
the application set before the first server published is replaced for good, also
when that start fails; the default logger stays set after a failed start; and a
provider the application sets after the first installation makes the servers that
follow non-global, so set your own providers before `Run`, or not at all. A panic
while the telemetry is published rolls the start back like one in `PreRun`.

Four limits of this chain are accepted, and not bugs:

- Interceptors you pass as `grpc.ChainUnaryInterceptor` or
  `grpc.ChainStreamInterceptor` through `WithGRPCServerOptions` run before
  telemetry, so what they reject is not measured. Use `WithGRPCUnaryInterceptors`
  and `WithGRPCStreamInterceptors` for authentication. The same goes for an
  interceptor that extracts the trace context from the request: to take effect
  before the server span starts, it has to be passed as a server option, or the
  span becomes a root span.
- A single `grpc.UnaryInterceptor` or `grpc.StreamInterceptor` passed as a server
  option stands outside the whole chain, the recovery included: a panic in it is
  not recovered. It sees the error of a call as the recovery returns it, with the
  status the caller gets, wrapping the original, so `errors.Is` and `errors.As`
  still find your errors in it.
  It also runs after the report: if it changes the error, the request log and the
  metrics have already recorded the status it received, and the caller sees the
  changed one. Do remapping in `WithGRPCUnaryInterceptors` or in a
  `grpc.ChainUnaryInterceptor` passed through `WithGRPCServerOptions`, which the
  report follows.
- The refusal of calls during a forced stop is a tap handler, and gRPC arms the
  deadline timer of a call before the tap handler runs. The timer of a refused
  call stays armed until the deadline the client set. This is how grpc-go works
  inside; it is bounded by that deadline and does no harm while the server stops.
- The raw value of a panic goes to the server's logger, with the stack, and the
  description of a status goes to the call's span. Do not put secrets in panic
  values or in status messages.

The gRPC server returns nil from its shutdown only once it has stopped and every
handler has returned: it is created with `grpc.WaitForHandlers(true)`. After the
drain period it forces the stop and waits a fixed one second for it. When a handler
that ignores its context is still running, or a connection is stuck in its
handshake, `Run` returns an error that wraps `server.ErrForcedStopIncomplete`
(`stop still in progress after 1s; a handler may still be running`), and the
process should end. With two or more failures `Run` returns them joined, so
`errors.Is` finds each; one failure is returned as it is. A `Process` can have
`Shutdown` called without `Run` when a later process fails to prepare. A
`Shutdown` runs on a goroutine of netgex, so a panic in it is not one the caller
of `Run` can recover, and one that overruns its budget is abandoned, not
interrupted. gRPC waits for pending handshakes before it closes anything, so a new connection gets
`CLOSE_TIMEOUT`, and at least five seconds, to finish its handshake; gRPC's own
default is two minutes. Pass `grpc.ConnectionTimeout` among the gRPC server
options to change it.

The metrics server serves the default Prometheus registry, where applications
register their collectors, together with netgex's own per-server metrics.

### Readiness

`GET /health` says that the process is up and checks nothing. `WithReadiness` adds
`GET /readyz`, which says whether it can take traffic:

```go
server.WithReadiness(server.ReadinessCheck{Name: "database", Check: pool.Ping})
```

It answers 200 `{"status":"ready"}` when every check passes, and 503
`{"status":"unavailable"}` otherwise and once the server begins to stop. The caller
never learns the cause: it is logged, with the name of the check, as `not ready`. The
checks run at the same time and get two seconds together. All who ask at the moment
share one run, and its answer is given again for a second and a half, so a public path
costs the database at most one check in that time. A check that ignores its context
is not started again until it returns. The stop ends the context of the checks and
waits for them, for up to two seconds, before it stops the processes from
`WithProcesses`, so a check may use one. Route traffic by `/readyz`, and restart the
process by `/health`: a restart does not bring a database back.

### Request log

`WithRequestLogging`, with `WithRequestLogErrors` and `WithRequestLogRefusals(false)`,
replaces a logging interceptor of your own: remove that one when you turn them on. With
both, a failure is logged twice, and the interceptor still writes the message of a
refusal that the setting leaves out.

### Security defaults

The defaults favor a service that is easy to start, not one that is closed. Check
them before it is reachable from outside:

- The metrics server (`:9091`) and the pprof server (`:6060`) listen on all
  interfaces, and neither has authentication.
- pprof is on by default. Its port serves the pprof handlers and nothing else, not
  `http.DefaultServeMux`: expvar's `/debug/vars`, fgprof and statsviz are not
  served there. Mount them yourself if you want them.
- `WithPprof(false)` stops the pprof listener, but importing `net/http/pprof`, as
  netgex does, registers its handlers on `http.DefaultServeMux`, so any other
  server of your program that serves that mux still exposes them.
- gRPC reflection and the Swagger UI are on by default too.
- Panic recovery and the refusal of calls during shutdown are interceptors and a
  tap handler, and gRPC lets a single `grpc.UnaryInterceptor` or
  `grpc.StreamInterceptor` server option run ahead of both. Such an interceptor
  sits outside the outer recovery, so a panic in it still ends the process. The
  refusal is a tap handler, which runs before every interceptor; but if you pass a
  `grpc.InTapHandle` of your own, gRPC accepts only one, the refusal falls back to
  the interceptor chain, and a single interceptor of yours can then do its work
  before it is refused. Use `WithGRPCUnaryInterceptors` and the
  `WithAdditional…` options, and leave the tap handler to netgex, where you can.

Bind the diagnostic servers to loopback, or to a private interface, unless a
network policy keeps them away from untrusted clients:

```go
server.WithMetricsAddress("127.0.0.1:9091")
server.WithPprofAddress("127.0.0.1:6060")
```

### JSON Options
The gateway server supports customizable JSON marshaling through `runtime.ServeMuxOption`:

```go
server.WithGatewayMuxOptions(
	runtime.WithMarshalerOption(runtime.MIMEWildcard, &runtime.JSONPb{
		MarshalOptions: protojson.MarshalOptions{
			UseProtoNames:   true,
			EmitUnpopulated: true,
			UseEnumNumbers:  false,
			AllowPartial:    true,
			Multiline:       true,
			Indent:          "  ",
		},
	}),
)
```

Options include:
- `UseProtoNames` - Use proto field names instead of JSON names
- `EmitUnpopulated` - Include unpopulated fields in output
- `UseEnumNumbers` - Use enum numbers instead of string names
- `AllowPartial` - Allow partial messages
- `Multiline` - Format output with multiple lines
- `Indent` - Set indentation for multiline output

## Custom Processes

You can add custom processes to the server by implementing the `Process` interface:

```go
type Process interface {
	PreRun(ctx context.Context) error
	Run(ctx context.Context) error
	Shutdown(ctx context.Context) error
}
```

Then add your process to the server:

```go
server.WithProcesses(yourCustomProcess)
```

### Workers

`server.NewWorker` makes a process of one function:

```go
server.WithProcesses(server.NewWorker("consumer", func(ctx context.Context) error {
	return consumer.Run(ctx)
}))
```

The context ends when the server begins to stop, and the stop waits for the function
before it goes on to the processes given before the worker. An error returned before
that stops the server, so a failure that must not do so is handled in the function. One
that returns nil has done its work, and the server goes on.

`worker.Worker` is a process that works in passes, one at a time, and needs no loop of
yours. A periodic one waits for its next tick after every pass:

```go
sweep := worker.NewPeriodic(worker.Config{
	Name:      "sweep",
	Interval:  time.Minute,
	PassLimit: 20 * time.Second,
	AfterPass: func(ctx context.Context, pass worker.Result) {
		switch {
		case pass.Ended && pass.Err == context.Canceled: // only the stop
		case pass.Failures >= 3:
			logger.ErrorContext(ctx, "sweep keeps failing", "failures", pass.Failures, "error", pass.Err)
		case pass.Err != nil:
			logger.WarnContext(ctx, "sweep failed", "error", pass.Err)
		case pass.Recovered:
			logger.InfoContext(ctx, "sweep works again")
		}
	},
}, store.DeleteExpired) // func(ctx context.Context) error
```

The example compares with `==` because `errors.Is` also finds the stop in a joined error,
and would hide the real failure joined to it.

A polling one goes straight on while a pass found work, and otherwise waits the interval:

```go
outbox := worker.NewPolling(worker.Config{
	Name:      "outbox",
	Interval:  5 * time.Second,
	End:       fence, // a second context that ends this worker
	Terminal:  func(err error) bool { return errors.Is(err, errSchemaTooNew) },
	AfterPass: report,
}, queue.SendNext) // func(ctx context.Context) (worked bool, err error)

server.WithProcesses(sweep, outbox)
```

- The first pass starts at once, or after `InitialDelay`, which `Wake` cuts short. The ticks
  of a periodic worker count from that pass, and those that come during a pass are dropped.
  After a failure both kinds wait the whole interval, which is at least
  `worker.MinInterval`, one millisecond, unless `Wake` is called, and the ticks count from
  the pass that follows.
- `Wake` asks for a pass now, for example when new work was stored: a waiting worker starts
  it at once, and calls during a pass bring one more directly after it, however many come.
  Otherwise the ticks stay where they are.
- When the server stops, no further pass starts and the context of the one under way ends.
  With `DrainTimeout` that context stays alive for up to this time, so that the pass can
  finish. Keep it shorter than the close timeout of the server. `End` always ends it at once.
- An error never stops the server. One that `Terminal` accepts stops the worker alone.
- `AfterPass` hears every pass, one that failed after the end too, with `Ended` set. The
  worker logs only its start, its stop, a missing `AfterPass` and a panic that `RecoverPanic`
  caught.
- A panic is not recovered and ends the program, as with `scheduler.Poll`. That of a
  scheduled job is logged, and the job runs again. With `RecoverPanic` a panic of a pass
  is a failure like any other, a `*worker.PanicError`. The worker always logs it itself,
  once, at Error with the stack, so `AfterPass` need not. The log and the text of the error
  give an error of the Go runtime in full and of any other value only its type, because its
  text may quote private data, and the logged stack leaves the arguments of the calls out.
  `PanicError` has the value itself and the whole stack: take care where you write them.
  A panic of `AfterPass` or `Terminal` still ends the program.
- It takes no lock and runs on every replica. For a lock, cron, audit or metrics use a
  scheduled job.

The package `worker` brings in no other library. The names it had in `scheduler`, such as
`scheduler.NewPeriodic` and `scheduler.WorkerConfig`, still work and are deprecated.

### Scheduled jobs

Register jobs before running the server and pass the scheduler to `WithProcesses`.

```go
jobs, err := scheduler.New(logger, scheduler.WithShutdownTimeout(10*time.Second))
if err != nil {
    return err
}
if err := jobs.AddJob(scheduler.Job{
    Name:       "reconcile",
    Schedule:   scheduler.Every(time.Minute),
    RunOnStart: true,
    Timeout:    20 * time.Second,
    Fn: func(ctx context.Context) (any, error) {
        return nil, reconcile(ctx)
    },
}); err != nil {
    return err
}
srv := server.NewServer(server.WithProcesses(jobs))
```

To run a method of a `connect.Server` through its interceptors, make `Fn` with
`schedule.Func` of `transports/schedule`.

Use `scheduler.Cron("0 2 * * *")` for a calendar schedule. Cron uses UTC by
default. Set another time zone with `scheduler.WithLocation(loc)`. Each job
skips overlapping runs within the process. A job panic is logged with the job
name, and later runs continue. The timeout and shutdown cancel the job context,
so job functions should return promptly on cancellation. The scheduler is
single-use. `scheduler.Every` accepts intervals of at least one millisecond.
For example, use `scheduler.Every(100 * time.Millisecond)` to schedule a job ten times per second.
Actual start times depend on system load and job execution time.
When running the scheduler without a server, call `Shutdown` to cancel and
drain jobs after `Run` returns.

For multiple replicas, pass `scheduler.WithLocker(pglock.New(pool))` and assign
each job a unique, nonzero `LockID` that is the same on every replica. The pool
must connect directly to PostgreSQL or through a session-affine proxy. Transaction
and statement pooling, including PgBouncer in those modes, is not supported. Prefer
a dedicated pool because a running job holds one session until it finishes.

The lock keeps two runs of a job from overlapping. It does not make the job run once for
all replicas: one whose time comes after the run has ended runs the job again. With
`Every` each replica counts from its own start, so the job runs up to once per interval on
each of them; with `Cron` a clock that is late by more than the job takes is enough. Make
a job harmless to repeat, or record in your store what is done.

`scheduler.WithLockTimeout(d)` bounds the whole lock acquisition call, including
pool checkout; its default is 10 seconds. A timeout skips the run and is logged
as a lock error. This deadline is independent of `Job.Timeout`, which bounds only
the callback, and the 5-second unlock budget. Unlock uses a context that scheduler
shutdown does not cancel.

PostgreSQL advisory lock mutual exclusion holds while the backend session that
took the lock survives. If a job's side effects must remain exclusive across
session loss, the resource performing those side effects must fence stale workers.
Lock contention skips the run at debug level. Store errors are logged at warn
level. Run the PostgreSQL adapter integration test with
`NETGEX_TEST_DATABASE_URL` set to a test database.

Use `scheduler.WithAuditLogger(audit)` to record starts and outcomes in
application-owned storage. Use `scheduler.WithMetrics(reg)` to register job
durations, outcomes, in-progress jobs, and last-success timestamps with
Prometheus. If `reg` is a private registry, configure a scrape handler that
gathers it; the server's built-in metrics endpoint gathers only the default
registry and its own registry.

### Polling loops

`scheduler.Poll` runs a step until its context ends. While the step reports
work it runs again at once; after an idle or failed pass it waits the interval.
A failure goes to the callback and never ends the loop. The one failure left
out is the end of the context itself: the context has ended and the error
matches its `Err()` or its `context.Cause` with `errors.Is`. Any other failure
is reported even during shutdown, and no step follows it.

```go
err := scheduler.Poll(ctx, 5*time.Second, func(ctx context.Context) (bool, error) {
    claimed, err := queue.ClaimOne(ctx)
    return claimed, err
}, func(err error) {
    logger.ErrorContext(ctx, "poll failed", "error", err)
})
```

The interval must be at least one millisecond. `Poll` runs on the caller's
goroutine and returns nil when the context ends. It takes no lock, records no
metrics and does not recover panics, so it suits work that every replica may
poll because the step claims each item itself. As a process of the server, use
`worker.NewPolling` instead. Use a `Scheduler` job with a
`Locker` when only one replica may run the work.

## Examples

See the `examples/` directory for complete examples of how to use the server package:

- `simple/` - Basic gRPC and gateway server setup
- `advanced/` - Advanced configuration with service registration, Swagger, and more
- `json/` - Examples of JSON configuration for the gateway
- `config/` - Environment-based configuration examples

## Development

### Task Runner

This project uses [Task](https://taskfile.dev) as a task runner instead of Make. To get started:

1. Install Task: `go install github.com/go-task/task/v3/cmd/task@latest`
2. Run `task` to see available commands

`task ci` runs everything a pull request has to pass, and GitHub runs the same command: the build, the
linter, the check of `go.mod` and of the generated code, all the tests with the race detector and
PostgreSQL, the coverage, the tests again with newer versions of gRPC, and the fuzzing. It takes a few
minutes and needs Go, Docker and Task; every other tool runs at the version `Taskfile.yml` names. It
changes no files, except that an input which fails the fuzzing is kept in `testdata`, for you to commit
with the fix.

Its parts, while you work:
- `task check` - Everything that runs no tests: `build`, `lint` and `generated`
- `task fix` - Tidy `go.mod`, format the code and fix what the linter can
- `task proto` - Generate the code of the option for contracts and of the test services
- `task test` - Run the tests; `task test:unit` runs only those next to the code
- `task test:coverage` - Run all the tests, with PostgreSQL, and write `coverage.html`
- `task test:newer` - Run the tests with newer versions of gRPC and its gateway
- `task test:fuzz` - Fuzz the parsers of requests, for longer with `TIME=5m`
- `task vulnerabilities` - Look for known vulnerabilities; not a part of `task ci`, on GitHub it only informs

### Tests

- Unit tests are next to the code: the tests of `name.go`, its fuzz tests included, are in
  `name_test.go`, and there is no test file without the file it tests. The one exception is
  `example_test.go`, which the documentation shows as a whole program.
- `tests/integration` uses the public packages as an application does: `server` starts whole servers
  and calls them, `interceptors` runs the shared interceptors together, `mcp` signs an assistant in,
  `pglock` needs PostgreSQL.
- `tests/e2e` runs a whole application as separate processes and uses it from outside: methods
  over gRPC, HTTP, MCP, the command line and a schedule, failures, health and metrics, SIGTERM, and a
  replica that takes over a job.
- `tests/arch` checks these rules.

`task test` skips the tests that need PostgreSQL unless `NETGEX_TEST_DATABASE_URL` names a test
database. `task ci` and `task test:coverage` start one in Docker when it is not set, and fail when less
than 90 % of the statements of the library are covered.

### Release Process

The project follows a structured release process:

1. Prepare a release: `task prepare-release -- 1.2.3`
2. Update the CHANGELOG.md
3. Create the release: `task release`

For detailed information about creating releases, see [docs/RELEASING.md](docs/RELEASING.md).

## Related Documentation

### Official Documentation
- [gRPC](https://grpc.io/docs/) - gRPC documentation
- [gRPC Gateway](https://grpc-ecosystem.github.io/grpc-gateway/) - gRPC Gateway documentation
- [Protocol Buffers](https://protobuf.dev/) - Protocol Buffers documentation

## License

This project is licensed under the MIT License - see the [LICENSE](LICENSE) file for details.
