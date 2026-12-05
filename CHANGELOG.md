# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added
- None

## [1.3.0] - 2026-12-04

Code written against 1.2.0 still compiles, unless it writes `config.Config` as an
unkeyed literal: the struct gained fields. Read "Changed" before upgrading: some
defaults behave differently.

### Added
- Panic recovery for unary and streaming calls, on by default, with the
  `netgex_grpc_panics_total{method}` counter. `WithRecovery(false)` or
  `GRPC_RECOVERY_DISABLED=true` turns it off.
- `WithRequestLogging(enabled bool)` / `GRPC_REQUEST_LOGGING`: one log line per
  handled call with method, the code the handler returned and duration. Messages
  and metadata are never logged.
- `WithPanicHandler`, a function the built-in recovery calls with every panic it
  recovers, so that reporting to an error tracker can coexist with it.
- `WithCallSpans(enabled bool)` / `GRPC_CALL_SPANS_DISABLED`: turn off the span the
  server records for every call, keeping the tracing provider and the spans of
  your own code. See "Changed" for why you may want to.
- `WithHealthServer`, to set statuses on the gRPC health service.
- `WithAdditionalServices`, `WithAdditionalGRPCServerOptions`,
  `WithAdditionalGRPCUnaryInterceptors`, `WithAdditionalGRPCStreamInterceptors`
  and `WithAdditionalGatewayMuxOptions`, which append where the older options
  replace.
- `WithPprof`, `WithSwagger` and `WithSplash`; `SPLASH_DISABLED`.

### Changed
- **A panic in a gRPC call no longer ends the process.** The caller gets
  `codes.Internal`. A `grpc.UnaryInterceptor` or `grpc.StreamInterceptor` passed
  as a server option is outside this protection. A log handler that panics while
  netgex writes about a call loses that record and nothing else. If you relied on the restart, alert on
  `netgex_grpc_panics_total` or turn recovery off.
- **Interceptors of your own no longer see handler panics.** The built-in
  recovery sits next to the handler, so an interceptor that recovers or reports
  panics, such as go-grpc-middleware recovery sending to Sentry, receives the
  `codes.Internal` error it returns instead of the panic. Report from
  `WithPanicHandler`, which is called once per recovered panic, or pass
  `WithRecovery(false)` to get the earlier flow back: then your interceptor sees
  the panic, and without one the process ends. Goroutines a handler starts, and
  the decoding of requests and encoding of responses, are outside recovery.
- The telemetry series `<namespace>_grpc_requests_total`,
  `<namespace>_grpc_request_duration_seconds` and `<namespace>_grpc_stream_*`
  moved from the default Prometheus registry to the per-server registry. Code
  that gathers `prometheus.DefaultGatherer` itself no longer sees them; the
  metrics server still serves both registries.
- The metrics scrape now continues past a failing collector: it answers 200 with
  the data that gathered, and logs the error, where 1.2.0 answered 500.
- The `method` label of call metrics and of `netgex_grpc_panics_total`, and the
  name and `rpc.method` attribute of call spans, hold only methods the server
  serves. A call to a method it does not serve, which a client may name freely,
  is recorded as `unknown`. Only calls that reach the interceptors can be such
  calls, that is with an unknown-service handler installed
  (`grpc.UnknownServiceHandler`); gRPC answers any other call to an unknown
  method itself.
- **CORS headers are sent only with `WithGatewayCORS`.** Without it, earlier
  versions answered every origin with `Access-Control-Allow-Origin: *`. To keep
  that, pass `WithGatewayCORS(cors.Options{})`.
- **The pprof port serves the pprof handlers only,** on a mux of its own, GET only
  (HEAD and other methods get 405, a redirect of the mux included: a POST to
  `/debug/pprof` is refused, not redirected), and no longer `http.DefaultServeMux`. What the application
  registered there is not reachable on it: a `/metrics` handler, and also
  expvar's `/debug/vars`, fgprof and statsviz, which register on the default mux
  and were served on the pprof port before. To keep one of them, mount its
  handler yourself: import `expvar` and serve `expvar.Handler()` from a server of
  your own, for example. A custom `METRICS_PATH` is served by the metrics server,
  next to `/metrics`. Importing `net/http/pprof` still registers its handlers on
  the default mux: a server of your own that serves that mux exposes them.
- The gRPC health service reports `NOT_SERVING` as soon as the server starts to
  stop.
- The context of every process, including those added with `WithProcesses`, is
  canceled right after that, also when another process failed. It carries the
  values of the context given to `Run`, but not its deadline.
- The metrics and pprof servers stop last, so that metrics can be scraped and a
  profile taken while the application drains, and a running profile does not
  delay the application's servers.
- The gRPC server does not wait for a handler that ignores its context longer
  than one second past its drain period. From that moment new calls are refused
  with `codes.Unavailable`, also on a connection that is still open, and also
  when the application passed a `grpc.UnaryInterceptor` or `grpc.StreamInterceptor`
  server option: the refusal sits in a tap handler, which runs ahead of every
  interceptor. gRPC accepts one tap handler, so with a `grpc.InTapHandle` of your
  own the refusal falls back to the interceptor chain, and the server logs a
  warning. Two limits remain, and they are not bugs of the refusal: an interceptor
  passed as a single `grpc.UnaryInterceptor` or `grpc.StreamInterceptor` option
  runs outside the outer recovery, and with a tap handler of your own such an
  interceptor can still do work before the refusal reaches it.
- **A forced gRPC stop that does not complete is an error.** The server is created
  with `grpc.WaitForHandlers(true)`, so a stop returns only when every connection
  is closed and every handler has returned. Shutdown, and so `Run`, no longer
  returns nil while that is not so. After the drain period it forces the stop and
  waits a fixed second, not configurable; a handler that respects its context
  returns within it and is not an error. A handler that ignores its context, or a
  connection stuck in its handshake, makes Shutdown return an error that wraps
  `server.ErrForcedStopIncomplete`: `grpc: forced stop did not complete: stop
  still in progress after 1s; a handler may still be running`. The process should
  end after this error. The handshake timeout of new connections follows
  `CLOSE_TIMEOUT` (at least five seconds, where gRPC's default is two minutes),
  because gRPC waits for pending handshakes before it closes anything; a
  `grpc.ConnectionTimeout` among `WithGRPCServerOptions` replaces it.
- **`Run` returns every failure, not the first.** When two or more things fail,
  the errors are joined with `errors.Join`, so `errors.Is` finds each of them: a
  process that failed while another was stopping, the cause that began the
  shutdown, and every shutdown error, such as a gateway that ran out of time to
  drain next to an incomplete gRPC stop. A single failure is returned as it is,
  not wrapped in a join. The telemetry service joins its own shutdown errors the
  same way. When a process fails to prepare, the error is logged first, and the
  processes prepared before it are stopped again, also when it panics, a
  `RegisterGRPC` of a service for one, before the panic goes on, so the addresses
  that were bound are free again (the process that panicked is not stopped: it
  has not finished preparing, and the gRPC server releases its own address
  itself): `Shutdown` is called on a
  process that was prepared and never ran, so a `Process` must cope with that.
  The telemetry service stops the providers it had started, and makes its
  providers and propagators the global OpenTelemetry ones only once every process
  of the server has been prepared and the gateway has registered its handlers, so
  a server that fails to start leaves the globals, and another server's
  providers, as they were. That holds for
  `slog.SetDefault` too, with the `global` logging backend: it is called with the
  providers, no longer in `PreRun`. Everything that can fail in starting a server
  now fails before that point. When the telemetry service stops, before its
  providers are stopped, it retires what it published: each of the tracer
  provider, meter provider and propagator that is still the one this server set
  is replaced by one that does nothing (a no-op provider, a propagator with no
  fields), so a process that fails a moment after the publication, or an
  application that goes on after `Run` returns, is never left with a stopped
  provider, or with a propagator that carries the baggage and the trace of a call
  into every request it makes. What was there before is not put back: the SDK
  binds its default providers to the first provider ever set, for good, and they
  would go on delegating to one that has stopped. A global that the application, or
  another server, set since is left alone, whatever order two servers stop in. The
  default logger is never touched on the way out: the configured logger, and the
  `log` package that follows it, stay to the end, as in 1.2.0. A start that is
  abandoned just as it publishes, the context having ended between the check and
  the call, publishes anyway, and the shutdown that follows retires it: the
  window is harmless.
- **The gRPC, gateway, metrics and pprof servers bind their addresses in
  `PreRun`, before they serve, not in `Run`.** An address that is taken now fails
  the start before any process runs, and before the telemetry providers are made
  global. The error names the address as before, and `Shutdown` releases an
  address that was bound and never served. Calling the gRPC server's `Run` before
  its `PreRun` is an error (`netgex/grpc: Run before PreRun`).
- **The gateway registers its handlers in `Run`, after the gRPC server serves, and
  the telemetry providers, with the level of the default logger, become global once
  that has succeeded.** The gateway waits for the gRPC server's signal that it
  serves, given immediately before `Serve`, and registers after it, so
  `RegisterHTTP` of a registrar may talk to the gRPC server, with a dial and a call
  with a deadline of its own, as it could at 1.2.0, where the processes started
  together. A registrar that fails ends the start with its error and leaves the
  global providers and the default logger as they were; so does a start that is
  abandoned, because the context of `Run` ended, or one in which a process has
  failed, before that point. A line is logged before the registration starts. The
  providers become global after the registration, so after `StartupDelay`, which
  starts with the processes: spans started with `otel.Tracer` in that window go to
  the SDK's default provider, which records nothing. The level of the default
  logger (`LOG_LEVEL`) is the application's own setting and is applied first thing
  in `Run`, as at 1.2.0; only `slog.SetDefault` waits.
- A drain of the gateway, metrics or pprof server that ran out of time, when
  closing the connections then worked, is returned as that one error, not as a
  join of it with nil.
- **A process whose `Run` returns an error after the server stopped it now fails
  `Run`, unless the error is `context.Canceled`, `http.ErrServerClosed` or
  `grpc.ErrServerStopped`.** Those are what a worker returning `ctx.Err()`, an
  HTTP server and a gRPC server whose `Serve` began after its stop return when
  they are stopped: not failures, and a clean stop returns nil as in 1.2.0. They
  count only once this server has begun to stop, which is set before the processes
  are told to: the same errors before that fail `Run`, a `context.Canceled` that
  a process returns on its own while the server runs, or after the context given
  to `Run` ended and before `Run` noticed, included.
  Any other error a `Run` returns after the stop is reported, which 1.2.0
  ignored, `net.ErrClosed` for one, and so is an error joined to one of those: it
  carries more than the stop (`errors.Join(ctx.Err(), flushErr)`), and the rest is
  not dropped with it. Only a chain of single wrappers, `fmt.Errorf` with one
  `%w`, that ends in one of them counts as a stop. A status error with
  `codes.Canceled`, what a client call returns when its context ends, counts as
  one too, under the same rule. The whole chain is walked first, under one
  recover: a joined error anywhere in it, a node that is neither a wrapper of one
  error nor one of those errors, a chain that does not end in one of them, a
  `GRPCStatus` or `Unwrap` that panics, and a chain that is too long or leads back
  to itself all make the answer "failure", whatever the nodes before them say. So
  does a node that carries a gRPC status other than `Canceled`, wherever it stands:
  a `DataLoss` wrapper of a cancellation is a failure. A
  neighbor that ends with `context.Canceled` because another process failed is not
  added to that failure.
- **`Run` returns an error when a process is still running after it was stopped.**
  After stopping every process it waits up to `CLOSE_TIMEOUT` (one second after a
  gRPC stop that did not complete) for their `Run` methods to return. One that has
  not returned is reported with its index, wrapping `server.ErrProcessStillRunning`.
  In 1.2.0 `Run` neither waited for the processes' `Run` methods nor reported
  one that was still going.
- **A `Shutdown` that ignores its context no longer blocks the others.** Each
  process's `Shutdown` runs under a budget of `CLOSE_TIMEOUT` plus two seconds. A
  `Shutdown` that has not returned by then is left running, reported as an error
  wrapping `server.ErrShutdownTimeout`, and the next process is stopped. The errors
  a process returns are looked at by the server on its own terms: a bounded walk
  under a recover, so one that wraps itself, or whose `Unwrap` panics, neither
  hangs `Run` nor ends the process.
- **Every process stops with a context of its own that allows `CLOSE_TIMEOUT`,
  instead of one shared by all.** After a slow drain the telemetry service, and
  the processes from `WithProcesses`, used to receive an expired context, and the
  OpenTelemetry providers shut down without flushing. The telemetry service also
  looks at the context at the turn of each provider, the trace provider and then
  the meter provider: one that finds it ended, because the one before it used all
  the time or because it was given an ended one, gets one second of its own, so
  the SDK stops its worker and flushes rather than returning at once. The worst
  case of a shutdown is longer now: the gateway, the gRPC server and every other process
  can each use their full `CLOSE_TIMEOUT` in turn. Raise the kill or termination
  grace period of your platform (Kubernetes `terminationGracePeriodSeconds`, for
  one) to cover your slowest processes, or lower `CLOSE_TIMEOUT`. In full, the
  worst case is about (N + 1) x `CLOSE_TIMEOUT` plus two seconds for each
  process, where N is the number of processes (the gateway, the gRPC server, the
  metrics server, pprof when on, telemetry when on, and yours): each is stopped
  with its own `CLOSE_TIMEOUT`, and a `Shutdown` that overruns it is abandoned
  after two more seconds (the gRPC server needs one of them for its forced
  stop); `Run` then waits up to one more `CLOSE_TIMEOUT` for the processes' `Run`
  functions to return, or one second after a gRPC stop that did not complete.
- **The interceptor chain is: outer recovery, request logging, telemetry (spans
  and metrics), a recovery, your interceptors, inner recovery, the handler.**
  Telemetry used to sit after your interceptors, so a call one of them rejected,
  an authentication interceptor's `Unauthenticated`, got no span and no metric;
  now it does, and so does a call in which one of them panics: the recovery below
  telemetry makes it `codes.Internal` there, so it has its metric, its span with an
  error status and its completion log line. A panic is counted and logged once,
  where it is first recovered. The outer recovery wraps the request
  logging too, and a call whose returned error panics when its code is read (a
  typed nil receiver in its `GRPCStatus` or `Error` method) is answered with
  `codes.Internal` instead of ending the process. Every recovery reads the returned
  error inside its own guard, and the outer one, the last before gRPC, answers with
  the status error gRPC would have made of it (the code, message and details of a
  status error; `Canceled` or `DeadlineExceeded` for a context error, also when
  wrapped; `Unknown` for any other, and for a non-nil error that carries a status
  with the code `OK`, which is answered `Unknown`, as it has failed), so gRPC
  calls no method of the application's error when it answers, and a panic in
  `Error`, `Is`, `As`, `Unwrap` or `GRPCStatus` is a recovered panic of the call.
  The error it returns has the status precomputed, `GRPCStatus` returns it,
  and wraps the original: a single `grpc.UnaryInterceptor` or
  `grpc.StreamInterceptor` server option, which stands outside the chain, and a
  stats handler, find the errors of your domain with `errors.Is` and `errors.As`.
  The request log, the span and the metric of a call record the same code as the
  caller gets, a context error returned by a handler included, which was recorded
  as `Unknown` by the metric and the span before. This holds with request logging
  and telemetry off, which is the default. Your interceptors and the other
  recoveries see the error the handler returned, not a copy of it, so one that
  maps the errors of your domain to codes still finds them. A panic that only the outer recovery catches (one in
  the telemetry, or in an interceptor passed as a server option) gets the panic
  log line but no `rpc` completion line, as the logging does not see that call. Accepted limits: a single
  `grpc.UnaryInterceptor` or `grpc.StreamInterceptor` server option stands outside
  the recovery, so a panic in it is not recovered; interceptors you pass as
  `grpc.ChainUnaryInterceptor` or `grpc.ChainStreamInterceptor` server options
  (`WithGRPCServerOptions`) run ahead of telemetry, and so are not measured; use
  `WithGRPCUnaryInterceptors` and `WithGRPCStreamInterceptors` for authentication.
  An interceptor that extracts the trace context must be a server option to run
  before telemetry, or the server span becomes a root span. After a forced stop,
  gRPC leaves the deadline timer of a refused call armed until the client's
  deadline (grpc-go does so before the tap handler runs): bounded, and harmless
  while the server stops. The raw value of a panic goes to the server's logger and
  the description of a status to the call's span, so keep secrets out of panic
  values and status messages.
- **Panic recovery also catches `panic(nil)` under `GODEBUG=panicnil=1`,** where
  `recover` returns nil: a call is recovered because it did not return, not
  because of the value. `runtime.Goexit` in a handler is not a panic: it is not
  counted, logged or reported to `WithPanicHandler`.
- **With `WithOTEL`, the server records a span for every call.** Until now the
  unified OpenTelemetry configuration started a provider and recorded no call
  spans unless `TRACING_ENABLED` was also set. Now every RPC gets one server
  span, health checks and reflection included, and the volume of exported spans
  and its cost follow your call rate. If the application already records its calls,
  with otelgrpc for example, every call is traced twice: pass
  `WithCallSpans(false)` or `GRPC_CALL_SPANS_DISABLED=true`.

### Fixed
- The spans of a server's calls go to its own trace exporter. Before, they used
  the global provider, which a second server in the same process replaces. Spans
  your code starts with `otel.Tracer` still use the global provider, which is
  that of the server that set up tracing last.
- With OpenTelemetry enabled and its traces turned off, calls are no longer
  recorded with the global provider, even if `TRACING_ENABLED` is set.
- A second server in one process panicked on duplicate metrics registration.
- The gateway, metrics and pprof servers left connections open after a missed
  shutdown deadline.
- The gateway closed its backend connections when shutdown began, failing the
  requests it was still draining.
- The splash screen printed a broken Swagger link for a `host:port` HTTP
  address, and listed pprof when it was disabled.

### Removed
- The `app_version` gauge, which was registered but never set.

## [1.2.0] - 2026-09-05

### Added
- `WithHTTPTimeouts` on the server, and `HTTP_READ_TIMEOUT`,
  `HTTP_READ_HEADER_TIMEOUT`, `HTTP_WRITE_TIMEOUT`, `HTTP_IDLE_TIMEOUT` in the
  config. They are one option taking four values rather than four options,
  because setting half of this budget and believing the whole was covered is the
  defect being fixed.
- `gateway.Server.HTTPServer()`, so a caller can ASK the listener what budget it
  ended up with instead of trusting that an option arrived.

### Fixed
- The gateway's HTTP server bounded only request HEADERS. `ReadHeaderTimeout`
  was set to 5s with the comment "Prevent Slowloris attacks", and
  `ReadTimeout`, `WriteTimeout` and `IdleTimeout` were left at zero, meaning
  unlimited. The comment is true of the classic slow-header attack and false of
  a slow BODY: a client that sends its headers promptly and then dribbles a body
  was inside no budget at all. Measured against a service built on this module
  on 2026-09-05, two such requests ran for roughly 183 s and 420 s and BOTH were
  ended by the client — the server terminated neither, on a public
  unauthenticated endpoint.

### Changed
- **Behavioural default.** `HTTPReadTimeout` now defaults to 30s and
  `HTTPIdleTimeout` to 120s, where both were previously unlimited. Unbounded is
  the defect rather than the neutral choice, so the default had to move; a
  service that genuinely accepts slow client-streaming uploads raises it
  deliberately. `HTTPWriteTimeout` stays 0 on purpose — it bounds the WHOLE
  response, so any non-zero default would silently truncate server-streaming
  RPCs, which is a worse failure than the one being fixed.

## [1.1.0] - 2025-03-29

### Added
- Unified OpenTelemetry configuration (tracing, metrics, logging).
- Support for Grafana and Pyroscope integrations.
- HTTP endpoint for explicit trace generation.
- Configurable log level and `pprof` profiling via config.
- Dedicated telemetry server with new initialization logic.

### Changed
- Streamlined telemetry and metrics initialization in server run process.
- Renamed telemetry variables for consistency (`meterProvider` → `meter`, etc.).
- Updated Docker Compose configurations for OTLP and Tempo compatibility.
- Improved documentation: telemetry guide and examples.

### Removed
- Obsolete `test.go` file and outdated JSONConfig explanation from guide.

## [1.0.0] - 2025-03-19

### Added
- Introduced a **dedicated configuration package** for `netgex` server. 
- Added **unit tests** for configuration and gateway components.

### Changed
- Replaced `WithRegistrars` with `WithServices` for naming consistency.
- Updated **import paths** to use `pkg/service` for better structure. 
- Streamlined **server configuration** and improved option functions.
- Updated **gateway import paths** and added a new server implementation. 
- Enhanced **server initialization** and improved logging setup. 
- Removed `server.go` and restructured server initialization logic. 
- Updated `go.mod` dependencies and improved `Taskfile` commands.
- Adjusted **mock generation commands** in `Taskfile`. 
- Updated Swagger configuration to use a boolean flag. 
- Simplified splash screen **configuration** and removed unused app details.
- Enhanced **server tests** with error-handling scenarios
- Improved **Taskfile linting** and tidy-up imports. 

### Removed
- Removed `server.go` and restructured **server initialization logic**.)
- Removed **unused app name and version** from the splash screen. 

## [0.1.0] - 2024-03-19

### Added
- Initial release
- gRPC server implementation with reflection and health checks
- HTTP/REST gateway for gRPC services
- Metrics server for Prometheus
- Profiling server with pprof
- Configuration utilities
- Terminal splash screen
- Examples demonstrating various features