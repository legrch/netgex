# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [1.20.0] - 2026-12-31

### Added
- The package `transports/socket`, which serves a `stream.Server` on a Unix socket in a private directory, for local
  processes of one user. Both sides check the user of the peer, and `socket.Dial` gives a connection for
  `stream.NewClient`. It works on macOS and Linux.

## [1.19.0] - 2026-12-31

### Added
- The package `transports/stream` with a server and its client for unary methods over one framed stream, such as
  the stdin and stdout of a program that has no port. A call that the connection broke under says whether it never
  started (`stream.ErrNotStarted`) or its outcome is unknown (`stream.ErrOutcomeUnknown`), and so does an error that
  the server made after the method began. At the end of a stream the server drains its calls and their answers, also
  when it serves stdin and stdout and the peer has gone.

## [1.18.0] - 2026-12-30

### Added
- The package `refusal` for the errors with which an API refuses a call: a gRPC status with one `ErrorInfo`.
  A `refusal.Domain` names the API once, and its `Rules` answer for the errors of a module without their causes.
- `command.Main` runs a program under a context that SIGINT and SIGTERM cancel, and ends it with one line on stderr
  and 1 when it fails. A second signal ends the process at once.

## [1.17.0] - 2026-12-29

### Added
- The lines `job panicked`, `job failed` and `job exited without returning` of a `scheduler.Scheduler` have `failures`,
  the runs of this job that failed in a row.

### Changed
- The log and the audit of a `scheduler.Scheduler` give a panic as those of a `worker.Worker` do: an error of the Go runtime
  in full and of any other value only the type, as in `a value of type string`, and the stack without the arguments of
  the calls. Before they quoted the value and the whole stack, which may hold private data.

## [1.16.0] - 2026-12-28

### Added
- The package `worker` with the worker that was in `scheduler`: `worker.NewPeriodic`, `worker.NewPolling`,
  `worker.Worker`, `worker.Config`, `worker.Result`, `worker.PanicError` and `worker.MinInterval`. It brings in no other
  library, so a program that needs only a worker no longer gets gocron and Prometheus with it.
- `worker.Config.InitialDelay` is the wait before the first pass. `Wake` cuts it short, and a stop ends it with no pass
  made. The ticks of a periodic worker count from the first pass on. Without it the first pass starts at once, as before.

### Changed
- A worker with `RecoverPanic` logs every panic of a pass itself, once, as `pass panicked` at Error with the failures in a
  row and the stack, without the arguments of the calls. Before it did so only without `AfterPass`. An `AfterPass` that logs the panic too now makes a second
  line of it.
- The text of a `PanicError`, and the log of the worker, give an error of the Go runtime in full and of any other value only the
  type, as in `panic: a value of type string`, because its text may quote private data. `PanicError.Value` still has the
  value, and `PanicError.Stack` the whole stack. The jobs of a `scheduler.Scheduler` are logged and audited as before.
- The log of a worker says `component=worker`. It was `component=scheduler`.

### Deprecated
- `scheduler.Worker`, `WorkerConfig`, `PassResult`, `PanicError`, `NewPeriodic` and `NewPolling` are other names of what is
  in `worker` now. Programs that use them compile unchanged, except a `WorkerConfig` literal without field names: it
  needs the names, as the type has a new field.

### Fixed
- A job of a `scheduler.Scheduler` that panics with a value whose text ends the goroutine no longer keeps its run, and its
  lock, for ever.

## [1.15.0] - 2026-12-28

### Added
- `scheduler.WorkerConfig.DrainTimeout`: a pass under way when the server stops, or `Shutdown` is called, keeps its
  context for up to this time to finish. No further pass starts. Without it the context ends at once, as before.
- `scheduler.Worker.Wake` asks for a pass now: a waiting worker starts it at once, and calls during a pass bring one more
  directly after it. The ticks of a periodic worker stay where they are.
- `scheduler.WorkerConfig.RecoverPanic` makes a panic of a pass its error, a `*scheduler.PanicError` with the value and
  the stack, and the worker goes on as after any failure. Without `AfterPass` the worker logs it. Without the setting a
  panic ends the program, as before.

### Fixed
- A job of a `scheduler.Scheduler` that calls `panic(nil)` under `GODEBUG=panicnil=1` has the status of a panic. It was
  taken for one that exited without returning.

## [1.14.0] - 2026-12-28

**1.13.0 is retracted**: do not use it. Its option `netgex.rpc.v1.method` is gone, with no alias, and the options below
take its place. A contract that has the old one has to be changed.

### Added
- `proto/netgex/api/annotations.proto`: options that say how a method opens, one for each way in, beside
  `google.api.http`. `netgex.api.cli` makes it a command, with a summary for the help, `netgex.api.mcp` a tool of an
  assistant, and `netgex.api.schedule` lets a scheduled job call it. gRPC has none: every method of a registered service
  is on the gRPC server.
- The option `netgex.api.internal`: the method is for your own services only. It cannot have `google.api.http` or
  `netgex.api.mcp`. Netgex does not know who calls: a server that opens such methods on a network has to refuse callers
  that are not its own services, and `rpc.IsInternal` tells it which methods those are.
- `rpc.Command` and `rpc.Tool` read the names for `rpc.Bind`.
- `rpc.CheckOptions` refuses two methods with the same command or the same tool.
- `transports/cli` shows the summary of a command in its help and in the list of commands.
- `server.DeadlinePolicy.KeepAnswer` delivers the response of a unary call that succeeded after its server deadline.
  Without it such a call still answers `DeadlineExceeded`.
- `scheduler.Worker`: a background job as a process of the server, with no loop of its own. `scheduler.NewPeriodic`
  waits for the next tick after every pass, and `scheduler.NewPolling` goes straight on while a pass finds work. A
  limit for one pass, a second context that ends the worker and errors that stop it alone are settings, and one
  callback hears the result of every pass.
- `scheduler.MinInterval` is the shortest interval that `Every`, `Poll` and a worker accept, one millisecond as before.

### Changed
- `transports/cli`, `transports/mcp` and `transports/schedule` refuse a method that has options of netgex and not theirs.
  One without any works as in 1.12.
- `transports/grpc` serves every method of a service again. It and `server.Server` refuse a method whose options
  contradict each other.
- `inproc.Transport.Open` opens any unary method and takes no check for a transaction any more. Check the context in an
  interceptor instead.

### Deprecated
- `transports/inproc`: let a module hold the server of the other module and call it directly.

### Removed
- The package `proto/netgex/rpc/v1` with the list of transports, the shared name and `joins_transaction`, and
  `rpc.Options` and `rpc.Name`, which read them.

## [1.13.0] - 2026-12-27

### Added
- `proto/netgex/rpc/v1/options.proto`: the option `netgex.rpc.v1.method`, with which a contract says on which
  transports a method opens, what its name is there and whether it joins the transaction of its caller.
  `rpc.CheckOptions` checks it at the start of a program, `rpc.Name` gives it to `rpc.Bind`, and `rpc.Options`
  reads it. An option of your own works as before.
- `transports/inproc`: calls between the modules of one process through the generated clients, on the goroutine and
  in the transaction of the caller. The messages are copied, and the error of the method comes back unchanged.
  `inproc.NotStarted` tells a call that ended before the method started from one that may have taken effect.
- `transports/cli` runs any unary method. A repeated field is a flag given once for each element, and floating-point
  numbers, `google.protobuf.Timestamp` and `Duration` are flags too. `--request-file` gives the whole request in protobuf
  JSON from a file, or from stdin for `-`, for messages, maps, bytes and members of a oneof, and for secrets, which a
  command line shows to other processes. The help of a command names the fields that only it can give.
  **Compatibility**: `cli.New` takes requests it refused before, and the help of every command has one flag more. A
  field `request_file` keeps its flag.
- `cli.Commands.RunWithInput` is `Run` with a stdin.
- `cli.Commands.ExitCode` chooses the exit code of a failure from the error and from whether the method had started. The
  error matches `cli.ErrNotWritten` when the method succeeded and its response was not written.
- `cli.Commands.AnswerCode` chooses the exit code of a response, for a contract that tells a refusal in it. The code
  stands when the response is then not written.
- `cli.NewMethods` takes methods behind the interface `cli.Method`, such as those of another process.

### Changed
- For methods that have the option, and only for them: every transport refuses one that does not list it, whatever its
  name comes from. `transports/grpc` leaves it out of its service, and `server.Server` does not start when it was
  registered on its gRPC server another way.

## [1.12.0] - 2026-12-24

### Added
- `command`: the table of the commands of a program, chosen by the exact first argument. It passes the
  arguments, the streams and the exit code on as they are.

### Fixed
- `rpc.Method.Call` and `CallJSON` no longer start a method when their context ended before it asked for its
  request, as when a call was cancelled while it waited in an interceptor. The transports over them follow.
  **Compatibility**: `decode` is not called for such a call, so a check of the context inside `decode` no longer sees
  it. Tell the outcome by whether `decode` returned nil: before that the method did not run, whatever the error is, and
  after that the method may have taken effect, so do not repeat the call.
- `interceptors/deadline` no longer starts a method after its limit, as when an interceptor inside it took too long.
- `cli.Commands.Run` reports a response that its writer took only a part of without an error, instead of exiting
  with 0.

## [1.11.1] - 2026-12-24

### Fixed
- `scheduler.Scheduler.Shutdown` no longer keeps a processor core busy while it waits for a job to return.

## [1.11.0] - 2026-12-24

### Changed
- The telemetry service stops after the processes of the application, not before them: what they record
  while they drain is sent. A server with telemetry prepares it before them too.
- An endpoint of telemetry that could not work stops the start: a Pyroscope one that is no URL, an OTLP one
  with another scheme than `http` or `https`, a user or a query in it, and an `http://` one with the insecure
  setting off. Before, the server started and sent nothing.
- An empty OTLP endpoint, as in a configuration built by hand, is `localhost:4318`.

### Added
- An OTLP endpoint can be a URL, with a path before the one of the signal, such as `https://host/otlp`.

### Fixed
- `OTEL_INSECURE=false`, `TRACING_INSECURE=false` and `METRICS_INSECURE=false` always mean `https`. An
  `OTEL_EXPORTER_OTLP_ENDPOINT` with `http://` in the environment, which the SDK reads, turned it off, and the
  headers with the credentials went in plain text. A redirect to `http` is refused. The path of the variable
  is no longer added to the endpoint either.
- A batch timeout of zero, as in a configuration built by hand, no longer keeps a processor core busy, and a
  negative batch size no longer panics.
- The temporary files of a multipart upload are removed after a handler of the gateway, and after any behind
  `httpx.LimitBody`. They stayed for good.
- The log no longer has the user and the password of a Pyroscope endpoint.
- A Pyroscope server that hangs no longer holds the stop of telemetry past its time.
- `OTEL_PROTOCOL=grpc`, which never had an effect, is reported in the log. The documentation says so of
  `METRICS_PORT` too, what the mutex and block profiles need and that sampling does not follow the caller.
- The examples in the documentation compile, and those in `examples` wait for the server to stop.

## [1.10.1] - 2026-12-24

### Changed
- `server.WithConfig` copies the configuration. The options after it no longer change yours, so two servers
  can share one, and what you change in yours afterwards no longer reaches the server.

### Fixed
- `transports/grpc` answers with the code, the message and the details of a `*connect.Error` that a method or
  an interceptor returns. Before, gRPC clients got `Unknown`, or `Internal` with the error mapper. gRPC
  interceptors find it with `errors.As`, and its cause goes to `ErrorMapperConfig.Log` and the request log.
  The text of an error that a connect client got from another service no longer reaches callers of a server
  without the mapper.
- The gateway reaches the gRPC server of its own process past `HTTPS_PROXY`, and passes on responses above
  4 MiB, which it answered with 429 after the method had run. The options of the gRPC server bound them.
- `TRACING_BACKEND=none`, the default, and `METRICS_BACKEND=none` no longer stop a server with telemetry
  from starting.
- `config.LoadFromEnv` with a prefix reads the telemetry variables with it too, such as `APP_TRACING_ENABLED`,
  and does not fail for a bad value of a variable that a prefixed one replaces.
- The banner has a link to the Swagger UI only when there is a document to show.
- The documentation says what a job lock does not do across replicas and which paths the gateway keeps, and
  its complete example compiles.
- `LOG_LEVEL` takes a level in any case, with spaces around it, and `warning`. Before, such as `DEBUG` was
  read as `info` without a word.

## [1.10.0] - 2026-12-24

### Added
- `server.WithHTTPMiddleware` puts middlewares around everything the gateway serves, and package `httpx` has
  three: `Recover` for panics of HTTP handlers, `LimitBody` for the size of a request and `HeadAsGet`.
- Package `ratelimit`: a limit for each key, and optionally for all of them together, with a bounded number
  of keys in memory.
- `server.WithClientAddress` and the package `clientaddr`: the network address a call came from, through the
  gateway and its proxies or directly, in the context of the call. A client cannot choose it.
- `server.WithReadiness` serves `GET /readyz` on the gateway: whether the application's checks pass. They
  are run once for all who ask at the moment, and the cause of a failure is logged and not answered.
- `server.NewWorker` makes a process of one function, which the stop of the server cancels and waits for.

### Changed
- The documentation says that a log adapter of your own is replaced by the request log and not combined with
  it, and what `InspectJoined` does with a classified error around several causes.

## [1.9.0] - 2026-12-23

### Added
- `server.WithRequestLogRefusals(false)` leaves out of the lines of `WithRequestLogErrors` an error that is a
  gRPC status itself, unless the line is at error level. By default the lines are as before.
- `scheduler.WithRunContext` gives jobs a context that comes from the one of `Run`: a job sees its values and
  is cancelled when it ends. By default a job sees neither and is cancelled when `Shutdown` begins, as before.

## [1.8.0] - 2026-12-23

### Security
- The minimum versions of the dependencies have no known vulnerability in the code that netgex calls.
  Before, 18 were known there. gRPC rises to 1.83.2, its gateway to 2.30.0, OpenTelemetry to 1.47.0,
  pgx to 5.9.2, `golang.org/x/net` to 0.64.0 and `klauspost/compress` to 1.20.2. A program that already
  selects these versions or later is not affected. The new versions bring three changes of their own:
  - OpenTelemetry keeps at most 2000 sets of attributes for one instrument and adds up the rest under
    `otel.metric.overflow`. It concerns an application that records its own metrics with more.
  - The OTLP exporters drop an export larger than 64 MiB and report it to the OpenTelemetry error handler.
  - The health service of gRPC has the method `List`, which returns the names and statuses that the
    application has set. Whoever may call `Check` may call it.

### Changed
- 25 indirect dependencies that only the tests of netgex needed are gone from `go.mod`.
- The documentation of `transports/mcp` says how to sign a user in through an authorization server, to
  check that a token is meant for the tools, and that a tool replaces another of the same name.

## [1.7.1] - 2026-12-23

### Fixed
- With `server.WithRequestLogErrors` the line of a call that a budget of `WithDeadlines` ended also has the
  error the handler returned after it. It had only the end of the budget.
- A second `Shutdown` of the telemetry with Pyroscope profiling no longer panics.
- The documentation says which logging and profiling settings have no effect: `LOGGING_LEVEL`,
  `LOGGING_FORMAT`, `LOGGING_FILE_PATH`, `LOGGING_ENDPOINT` and `PROFILING_SAMPLE_RATE`. The logger given to
  `server.WithLogger` decides the level, the format and the output, as before.

## [1.7.0] - 2026-12-23

Code written against 1.6.0 compiles unchanged, except a `DeadlinePolicy` or `ErrorMapperConfig`
literal without field names, and a server behaves as before. The module now needs Go 1.27, and
`google.golang.org/protobuf` rises to 1.36.11. The new MCP SDK dependency raises the minimum versions
of the `golang.org/x` modules; a program links it only with `transports/mcp`.

### Added
- `errx.Find` returns the classified error that decides how an error is reported. It is the
  classification step of the error mapper, which now calls it: unlike `errors.As`, it does not look into the
  branches of an error with several causes.
- `rpc` calls the methods of a connect-go v2 `connect.Server` from transports that are not HTTP,
  through the server's interceptors. `rpc.Bind` opens the listed methods under the names the
  contract gives them, and `Method.CallJSON` takes a protobuf JSON request.
- `transports/cli` runs such methods as commands, with the fields of the request as flags.
- `transports/mcp` offers such methods to assistants as tools of an MCP server. Each tool lists the
  response fields that may leave the process and says where its caller comes from. A field that is
  one `google.protobuf.Timestamp` is sent as an RFC 3339 string.
- `transports/schedule` runs such methods as jobs of `scheduler`, through the same interceptors.
- `transports/grpc` serves such methods on a gRPC server, with the interceptors of that server around
  them and the original error passed on. `rpc.Method.CallWithHeaders` returns the headers and trailers
  a method set.
- `server.WithRequestLogErrors` adds the original error of a failed call to its line of
  `WithRequestLogging`. It may contain private information.
- `DeadlinePolicy.KeepStatus` keeps an error that is itself a gRPC status when the budget of the
  call has fired, instead of answering `DeadlineExceeded`.
- `ErrorMapperConfig.InspectJoined` answers an error with several causes by the caller's context and
  its causes, `Unavailable` for a context error and `Internal` otherwise, instead of `Unavailable` for all.
- `interceptors/recovery`, `interceptors/observe` and `interceptors/deadline` are optional
  interceptors for a `connect.Server`.

### Fixed
- An HTTP client that sends `TE: trailers` can read an error with details. The gateway sent the
  binary `grpc-status-details-bin` trailer as text, which made the response malformed. It is no
  longer sent over HTTP; the body carries the details, and gRPC clients still get the trailer.
- `Scheduler.Shutdown` returns when its context ends also while a preparation or a start is in
  progress, for example a slow `Locker.RegisterLock`. The time given to the jobs begins after it.
- A log handler that panics no longer ends a run of the scheduler, or the process.
- `scheduler/pglock` keeps its documented bounds when a query fails: closing the connection counts
  against the same five seconds of an unlock, and against the context of a lock. A query without an
  answer no longer leaves the session, and the lock with it, open for up to 15 more seconds.

### Changed
- The module needs Go 1.27.
- golangci-lint is no longer a tool dependency in `go.mod`, which drops about 140 indirect
  requirements. The CI uses version 2.16.0.

## [1.6.0] - 2026-12-15

Code written against 1.5.0 compiles unchanged. Every addition is opt-in: definitions made by
`errx.Define` without the new options, and every error the mapper maps today, keep their text and
their status. The one byte-level change is the order of `ErrorInfo` metadata keys (see "Changed").

### Added
- `errx.New` declares a definition with a kind and a public message but no domain or reason. The
  error mapper sends its code and message with no `ErrorInfo`, and a lone `RetryInfo` when it
  declares `errx.Retry`. `errx.Fields` panics on such a definition.
- `errx.Text` sets the text `Error()` returns, for logs and wrapping, apart from the public message
  the mapper sends. Without it `Error()` returns the public message, as before.
- `Def.Derive` declares a definition that keeps its parent's kind, domain and reason and may change
  the public message (`errx.Message`, valid only in `Derive`), the text and the retry delay, and add
  fields. `errors.Is` reports a derived definition and its occurrences as every ancestor; a parent
  does not match its child, and siblings do not match each other. `Def.Is` reports the ancestors.
- `errx.NewScope` binds a domain, so a module writes `scope.Define(kind, reason, message)` instead
  of repeating the domain. Nothing is derived from Go symbols.
- `server.ErrorStatus` returns the status the error mapper sends for an error from a method that is
  not neutral, without logging, so a test can pin the wire bytes without a server. The mapper calls
  the same function.
- `scheduler.Poll` runs a step until its context ends: again at once while the step reports work,
  after the interval when it was idle or failed. Failures go to a callback and never end the loop.

### Changed
- The error mapper packs `ErrorInfo` deterministically. With two or more metadata keys, 1.5.0
  packed them in map order, so the same error could give different bytes from call to call; the
  bytes now stay the same, and may differ from 1.5.0 in key order only. The decoded details are
  unchanged, and so are the bytes of details with at most one metadata key.

## [1.5.0] - 2026-12-13

### Added
- `scheduler.Every` now accepts intervals as short as 1 ms. Existing intervals and cron schedules are unchanged.

## [1.4.0] - 2026-12-11

Code written against 1.3.0 compiles unchanged. Every addition is opt-in: a server built
without the new options behaves as before.

### Added
- `errx`, a transport-neutral error kernel with reusable definitions, public metadata, private causes and retry delays.
- `server.WithErrorMapper`, an opt-in unary and streaming gRPC error mapper that exposes `ErrorInfo` and optional
  `RetryInfo` through gRPC and the existing HTTP gateway status JSON.
- `server.WithDeadlines` adds opt-in gRPC deadlines for unary calls, with
  overrides by full method name. A zero override disables the server deadline
  for that method. Earlier client deadlines still apply.
- `scheduler` runs singleton interval and UTC-by-default cron jobs as a server
  process, with optional run on start, per-job timeouts and
  `WithLockTimeout` (10 seconds by default) for lock acquisition, plus panic
  recovery, bounded shutdown, audit records and Prometheus metrics.
- `scheduler/pglock` coordinates jobs across replicas with session-scoped
  PostgreSQL advisory locks and discards sessions when the lock or unlock
  outcome is uncertain. It requires a direct PostgreSQL connection or a
  session-affine proxy; transaction and statement pooling are unsupported.
  Mutual exclusion ends with session loss, so protected resources must fence
  stale workers when their side effects need continued exclusivity.

### Changed
- Streaming calls get no server deadline from `server.WithDeadlines`. Applying
  a budget to the transport context through a tap handler is planned separately.

## [1.3.0] - 2026-12-04

Code written against 1.2.0 still compiles, unless it writes `config.Config` as an
unkeyed literal: the struct gained fields. Read "Changed" before upgrading: some
defaults behave differently.

### Added
- `PanicStack(ctx)`: the stack of the panic a function passed to `WithPanicHandler`
  is called for, taken from the context it receives. For a panic in a method of the
  error of a call, read after the call returned, it is the stack of the method, where
  `debug.Stack()` in the handler would be that of the recovery.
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
  (HEAD, OPTIONS, also the server-wide `OPTIONS *`, and other methods get 405, a redirect of the mux included: a POST to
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
  same way. When a process fails to prepare, the processes prepared before it are
  stopped again, and the error is logged after that. The same holds when a
  `PreRun` panics (a `RegisterGRPC` of a service, for one), ends the goroutine with
  `runtime.Goexit`, or panics with `panic(nil)` under `GODEBUG=panicnil=1`, which
  `recover` cannot tell from no panic: a `PreRun` that did not return has not
  prepared, whatever its value. The process that failed or panicked is not itself
  stopped, as it never finished preparing: the gRPC server releases its own
  address, and stops a server it had made but not stored yet, with its stream
  workers. `Shutdown` is therefore called on processes that were prepared and
  never ran, and a `Process` must cope with that. The rollback does not depend on
  the logger: every line the server and its components write, at the start, in a
  rollback and in the goroutines of a shutdown, goes through a handler that drops
  a panic of the application's one, with the record. The panic of a `PreRun` goes
  on to the caller of `Run`, with the addresses that were bound free again.
  The telemetry service stops the providers it had started, also after a panic or
  a `runtime.Goexit` in its preparation, and registers each for that as soon as it
  exists.

  **The providers become the process-wide ones once, at the start of `Run`, after
  every process is prepared and the addresses are bound, and before any process
  runs.** A worker that takes a tracer or an instrument from the OpenTelemetry
  globals when it starts gets this server's, not an earlier server's or the SDK's
  default. A context that is already canceled at that point rolls the preparation
  back and starts no process; `Run` returns the rollback's errors, nil when it was
  clean. That holds for `slog.SetDefault` too, with the `global` logging backend,
  which is called right after the providers, with no lock held.

  **netgex installs three objects of its own into the OpenTelemetry globals, at
  most once per process, and swaps what they delegate to.** There is one tracer
  provider, one meter provider and one propagator, each holding the delegate that is
  current: the providers of the server that published last. The first server of a
  process installs them (with `otel.SetTracerProvider`, `otel.SetMeterProvider` and
  `otel.SetTextMapPropagator`), outside every lock of netgex; every later server only
  changes the delegate, and waits, before it starts a worker, until the global it
  needs has been written by the first one (or until its context ends, when it
  gives up and starts nothing). Only the globals a server published are written:
  a server that traces nothing never writes the tracer provider. A write is tried
  once: a setter that does not return (a panic or a `runtime.Goexit` in
  OpenTelemetry's setter, the error handler of the application included, see below)
  marks the global as failed for the rest of the process. The servers that follow
  find it so, publish nothing for it, and run with their own providers and no
  global: what that object delegates to stays what it was. A server whose context
  has ended claims no write and waits for none, also when what it waited for ends at
  the moment its context does. One that claims the write and whose context ends
  before it has published, including while it waits for the lock of the
  publications, publishes nothing and writes nothing, and gives the claim back, so
  that the next server installs: what OpenTelemetry hands over would otherwise be
  bound for good to a provider that is about to stop. The first server of the process publishes its
  delegate, and then writes: OpenTelemetry hands what was taken before any provider
  was set (package-level meters and their instruments) to that delegate's provider, at
  that moment. Any other server publishes after the write is done, so one that
  gives up while it waits has never been current and takes none of it. A server that
  stops retires its delegate, which restores the
  previous one that is still alive, so a start that fails after it published, or a
  server that stops first, does not take the providers of a server that runs. With
  no live delegate left they hand out tracers that start no span that records,
  meters that do nothing and a propagator that injects and extracts nothing, also
  to what was handed out before; the instruments of a meter provider that stopped
  record nothing, as the SDK's shut down provider has no reader left. The
  tracers and meters a package took, at package level or later, also while no
  server ran, follow the delegate that is current: a tracer kept from when nothing
  ran records once a server runs. An instrument stays with the meter provider that
  was current when it was created. **The workers of a server get the delegate that is
  current when they take a tracer or an instrument, which is the one of whichever
  server published last**: if another server of the process published between this
  server's publication and its worker taking a meter, the instrument is that
  server's, and records into its provider; when that server stops, instruments
  created afterwards are this server's again. This is the model, not a race to be
  closed: tracers, propagation and the meters taken through the globals follow the
  delegate. **Stopping writes no
  global:** OpenTelemetry has no compare-and-swap for them, so a write on the way
  out can overwrite a provider the application installed in the meantime. What the
  application sets after the first server published is left as it is. The default
  logger is never touched on the way out either, as in 1.2.0. The types behind
  `otel.GetTracerProvider()` and `otel.GetMeterProvider()` are netgex's, not the
  SDK's `*sdktrace.TracerProvider` and `*sdkmetric.MeterProvider`; `ForceFlush`
  called on either is forwarded to the current delegate.

  **A known limit of OpenTelemetry: the first handover is done once.**
  OpenTelemetry hands what was taken before a provider was set (package-level
  meters and their instruments) to the first provider, once, inside the setter, and
  reports every instrument the provider refuses to the error handler of the
  application, which by default logs through the `log` package, into the default
  logger of the application. If that handler, or the log handler it reaches,
  panics or ends the goroutine with `runtime.Goexit` during that first handover, the
  handover stops where it is, is not repeated, and the instruments that were still
  waiting stay disconnected for good. netgex does not intercept this: the fix belongs
  in the handler of the application, which must not panic or exit there. Replacing the
  error handler while a global is written was tried and removed, as it can recurse
  through OpenTelemetry's own default handler in versions where that type moved.

  **Observable instruments and their callbacks stay with the provider that made
  them.** An observable instrument remembers the delegate meter that created it, and
  `RegisterCallback` registers on that meter, not on whichever is current later. A
  callback that mixes instruments of different delegates, or of meters that differ in
  any part of the instrumentation scope (name, version, schema URL, attributes),
  of a delegate that has no meter provider, or that was not made by this meter,
  returns an error together with a no-op registration, never a nil one, so
  `Unregister` is always safe to call. An observable instrument that the SDK returns
  together with an error (for a name it does not accept) is wrapped like any other,
  so a callback of the meter that made it is accepted. The tracers and meters the globals hand out
  keep nothing per handle: every call resolves the delegate that is current, so an
  idle handle does not keep a retired provider alive (measured in
  `BenchmarkProcessTracerStart`, median of five runs: 547 ns/op with the SDK tracer,
  549 ns/op through the process-wide one, the same 528 B and 2 allocations; the
  figures move by about ten percent from one run to the next. The version and the
  schema URL of a tracer or meter are built into options once, and only instrumentation
  attributes are copied on a call).

  **A stop stops first and logs after.** The gRPC, gateway, metrics and pprof
  servers begin to stop before they write a line about it (the graceful and the
  forced stop of gRPC, the shutdown and close of the HTTP servers), and the drain
  period of gRPC is counted from the beginning of the stop, not from the end of a
  log line. The HTTP servers close their listeners, and the gateway ends its
  backend connections, before the line; gRPC closes the listener of a server that
  never served on the way out, after it, and one that serves has it closed by its
  stop. The telemetry service stops its providers before it logs, the server stops
  the processes before it writes the error of a failed start or of a failed
  process. The errors that wrap the application's own (a failed `PreRun`, a failed
  `RegisterHTTP`, a failed `Run`) call its `Error` method when somebody reads the
  text of the wrapper, not when netgex wraps it. The start lines go through the
  same guard. A process whose `Run` ends its goroutine with `runtime.Goexit` while
  the server is running fails the server with `server.ErrRunDidNotReturn` (new), as
  it has not returned. It is reported only then: once the server has begun to stop,
  or the context given to `Run` has ended, a `Run` that ends its goroutine counts as
  having returned, and nothing is reported.

  Five log lines change against v1.2.0, for whoever matches on them:
  - `Run` says `context canceled, stopped`, after the stop, where it said `context
    canceled, shutting down`, before it.
  - The telemetry service says `telemetry services shut down`, after its providers
    have stopped, where it said `shutting down telemetry services`, before.
  - `shutting down metrics server`, `shutting down gRPC-Gateway server` and `shutting
    down pprof server` became `metrics server shut down`, `gRPC-Gateway server shut
    down` and `pprof server shut down`, written after the stop.

  Each of the `... shut down` lines is written after the stop, at warn as `... shut
  down with an error` when the stop returned one; the error itself is reported once,
  by `Run`.

  A process whose `Run` does not return after it was stopped fails the server with
  `server.ErrProcessStillRunning`, once `CLOSE_TIMEOUT` has passed (a
  second after a forced stop that did not complete). `Run` then returns without it:
  its goroutine, and one goroutine of the server that waits for it, stay until that
  `Run` returns, if it ever does. The program should end after this error.

  **What netgex guards, what it does not, and what it needs from you.**
  - Guarded: a panic in a log handler netgex calls (the record is dropped); a panic
    in the `Error`, `Unwrap` or `GRPCStatus` method of an error netgex reads; a panic
    in `PreRun` (the processes prepared before it are stopped, the addresses
    released, and the panic goes on to the caller of `Run`).
  - Not guarded, and ending the program as in 1.2.0: a panic in `Process.Run` or
    `Process.Shutdown`; a panic in a `RegisterHTTP` registrar, which runs inside the
    gateway's `Run`; a panic in the OpenTelemetry error handler on a goroutine of the
    SDK (an exporter, a reader). Recovering them would hide a crash, so they end
    the program as a panic in any goroutine of the Go runtime does.
  - Handlers must return. A log handler, or an `Error` method, that blocks for good
    holds up the step that called it, and netgex puts no time limit on a log call.
  - `runtime.Goexit` cannot be intercepted in Go; no `recover` stops it. A log
    handler, an `Error`/`Unwrap`/`GRPCStatus` method or a process that ends a
    goroutine of netgex's with it is unsupported, and resources may then not be
    released. Where netgex calls a log handler on a
    goroutine of its own (`safelog.Call`) one that exits is survived.

  **Embedding.** The wrappers netgex hands to OpenTelemetry (tracer and meter
  providers, tracers, meters) embed the no-op types of OpenTelemetry
  (`go.opentelemetry.io/otel/trace/noop`, `.../metric/noop`), not the `embedded`
  marker types. A method that a newer OpenTelemetry adds to one of these
  interfaces, under the version in your `go.mod`, is then a no-op instead of a
  build error; the methods that matter are all forwarded.

  **An error handler that calls `otel.Meter` still deadlocks OpenTelemetry itself.** OTel v1.35 runs the handler for an invalid
  instrument it had buffered while it holds its own delegate lock, when the first
  provider is set; a handler that asks for a meter then waits for that lock. That is
  inside OpenTelemetry, and netgex cannot prevent it, but it is confined there: no
  lock of netgex is held while it happens, so every `Shutdown` goes on, and another
  server that needs that global waits for it only until its own context ends
  (`docs/telemetry.md`).

  **The scope of a tracer or a meter is resolved once.** `Tracer` and `Meter` apply the
  options of the caller when the handle is made, and read neither the slices nor the
  attributes again: the caller may reuse them. The options handed to the SDK on each
  call are made from that, with a copy of the attributes, which the SDK sorts in
  place: a tracer with instrumentation attributes used from many goroutines is free
  of data races. The servers of a process make their loggers the default one at a
  time, under a lock of their own, held for nothing else and never together with the
  lock of the publications: a package-log writer that blocks for good holds up the
  servers that set the default logger after it, and no publication of the providers.

  **What installing once means.** A provider or propagator the application set
  before the first server published is replaced for good, also when that start then
  fails: nothing puts it back. The default logger of the `global` backend stays set
  after a failed start, as after a stop. A provider the application sets after the
  first installation makes the servers that follow non-global: their delegates are
  published, but `otel` no longer reaches them, so their workers' spans and
  instruments are not recorded by them; the calls of each server keep their own
  provider. Set the providers of the application before `Run`, or not at all.

  The logger that becomes the default with the `global` backend is the application's
  own handler with the service attributes, not netgex's guarded wrapper: slog
  redirects the `log` package into a default logger whose handler is not its own,
  and a handler that writes through `log`, as the one a process has before it sets
  its own, would then call itself and wait for a lock it holds. The guarded wrapper
  is for the server's own use; a handler of the application that panics, which it
  guards against there, is dropped and counted, with nothing written about it.
- **The gRPC, gateway, metrics and pprof servers bind their addresses in
  `PreRun`, before they serve, not in `Run`.** An address that is taken now fails
  the start before any process runs, and before the telemetry providers are made
  global. The error names the address as before, and `Shutdown` releases an
  address that was bound and never served. Calling the gRPC server's `Run` before
  its `PreRun` is an error (`netgex/grpc: Run before PreRun`).
- **The gateway registers its handlers in `Run`, after the gRPC server serves.**
  The gateway waits for the gRPC server's signal that it serves, given immediately
  before `Serve`, and registers after it, so `RegisterHTTP` of a registrar may talk
  to the gRPC server, with a dial and a call with a deadline of its own, as it could
  at 1.2.0, where the processes started together. A registrar that fails ends the
  start with its error. The telemetry providers do not wait for it: they become
  global before any process runs, so a registrar and a worker use this server's
  providers; one that fails gives them back (see above). A line is logged before
  the registration starts. The level of the default logger (`LOG_LEVEL`) is the
  application's own setting and is applied first thing in `Run`, as at 1.2.0.
- A drain of the gateway, metrics or pprof server that ran out of time, when
  closing the connections then worked, is returned as that one error, not as a
  join of it with nil.
- **A process whose `Run` returns an error after the server stopped it now fails
  `Run`, unless the error is `context.Canceled`, `http.ErrServerClosed` or
  `grpc.ErrServerStopped`.** Those are what a worker returning `ctx.Err()`, an
  HTTP server and a gRPC server whose `Serve` began after its stop return when
  they are stopped: not failures, and a clean stop returns nil as in 1.2.0. They
  count only once this server has begun to stop, which is set before the processes
  are told to, or once the context given to `Run` has ended, which is the same
  thing said a moment earlier: a worker that watches that context and returns its
  error does so before `Run` has noticed, and has not failed. The same errors
  before either fail `Run`: a `context.Canceled` that a process returns on its own
  while the server runs is its own. A worker that holds the context given to `Run`
  and returns its error once it has ended has been stopped by it, whether that is
  `context.Canceled` or `context.DeadlineExceeded` (a deadline of that context, which
  is a stop on no other occasion): a deadline of the worker's own is a failure while
  that context has not ended. The two cannot be told apart by the error alone: once
  the context given to `Run` has ended by its deadline, any bare or singly wrapped
  `context.DeadlineExceeded` that a worker returns is taken for that stop, also when
  the worker's own timeout produced it.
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
  hangs `Run` nor ends the process. The budget of that walk, 256 errors, is one
  for the whole tree of an error, not for each branch, and the walk stops looking at
  the siblings once it is spent: a join of a million errors is answered at once.
- **Every process stops with a context of its own that allows `CLOSE_TIMEOUT`,
  instead of one shared by all.** After a slow drain the telemetry service, and
  the processes from `WithProcesses`, used to receive an expired context, and the
  OpenTelemetry providers shut down without flushing. The telemetry service also
  gives each provider, the trace provider and then the meter provider, a context
  made when its turn comes: it lasts the time that is left or one second,
  whichever is longer, and does not end with the one the service was given, which
  the SDK would otherwise find ended in the middle of its flush, or at once when
  an earlier provider used all the time. The worst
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
  where it is first recovered. **The error of a call is read once, by the outer
  recovery, which is the last before gRPC, and what it found is told to the request
  log, the span and the metric, which do not read the error themselves:** the code
  on the wire, in the log and in the metrics are one, also when an interceptor of
  yours has changed the error on the way out, and a panic in reading it is counted
  once, the panic handler is called once, with request logging and telemetry on or
  off. The recoveries before your interceptors only recover panics: they do not
  look at the error, so it reaches your interceptors as the handler returned it.
  **netgex answers what grpc-go answers**: the status is made by grpc-go's own
  `status.FromError`, and, for an error that is not a status,
  `status.FromContextError`, the sequence the gRPC server follows, so which of
  `GRPCStatus`, `Is`, `As` and `Unwrap` of your errors are called, and in what
  order, is whatever grpc-go does, with no bound and no mapping of netgex's own. A
  non-nil error that carries a status with the code `OK` is answered `Unknown`, as
  it has failed. The one thing netgex adds is a guard against panics: an error whose
  methods panic when it is read is answered `codes.Internal`, "internal error",
  recovered, counted and logged, instead of ending the process. A chain that wraps
  itself, as `Unwrap` returning its own receiver does, is a bug of the application:
  it is guarded only against panics, and grpc-go does not end for it either. The
  answer wraps the original error, with the status made once, so that gRPC meets
  no method of your error when it answers, and a single `grpc.UnaryInterceptor` or
  `grpc.StreamInterceptor` server option, which stands outside the chain, and a
  stats handler, find the errors of your domain with `errors.Is` and `errors.As`.
  This holds with request logging and telemetry off, which is the default. A panic
  that only the outer recovery catches (one in an interceptor passed as a server
  option) gets the panic log line but no `rpc` completion line, as the logging does
  not see that call. With `WithRecovery(false)` there is no outer recovery:
  request logging and telemetry then read the error each for itself, once, and gRPC
  reads it again; an error that panics when read is then reported as `Internal` by
  them, and ends the process in gRPC, as before. Accepted limits: a single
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
- **The code recorded for a call that ends with a context error changed.** The
  `status` label of `<namespace>_grpc_requests_total` and
  `<namespace>_grpc_stream_requests_total`, the `error.code` attribute of the call
  span, and the code of the request log line are now the code the caller gets: a
  handler that returns `context.Canceled`, or an error wrapping it, is recorded as
  `Canceled`, and `context.DeadlineExceeded` as `DeadlineExceeded`. They were
  recorded as `Unknown` before. Dashboards and alerts that select
  `status="Unknown"` to find such calls need the new codes. This holds with
  recovery turned off too.
- **With `WithOTEL`, the server records a span for every call.** Until now the
  unified OpenTelemetry configuration started a provider and recorded no call
  spans unless `TRACING_ENABLED` was also set. Now every RPC gets one server
  span, health checks and reflection included, and the volume of exported spans
  and its cost follow your call rate. If the application already records its calls,
  with otelgrpc for example, every call is traced twice: pass
  `WithCallSpans(false)` or `GRPC_CALL_SPANS_DISABLED=true`.

### Fixed
- **An error is answered as gRPC answers it, and read once per call.** See "The
  interceptor chain" above. The log handler's `panic(nil)` under `GODEBUG=panicnil=1`
  is a panic like any other for the guarded logger: no method returns a nil handler.
  A record the guarded logger drops is counted (the count is internal, read by the tests, and not exported as a metric) and written nowhere: not to standard
  error either, where a closed descriptor ends the process.
- **A server stuck in `slog.SetDefault` or in OpenTelemetry's global setters does
  not block the others.** `slog.SetDefault` is called with no lock of netgex held:
  it takes a lock of package `log`, which a log handler that writes through package
  `log` holds for good (see `docs/telemetry.md`). So are the setters of the
  OpenTelemetry globals, which run the error handler of OpenTelemetry under their
  own lock.
- **A panic in an interceptor passed as a server option, after the layers inside
  it have returned, is reported as `Internal` once.** The request log line, the
  span and the metric of that call say `Internal`, as the caller sees, not `OK`, and
  the panic is counted once. The line is written even when the panic passes through
  the request logging.
- **A panic while the telemetry is published rolls the start back, and a context
  that ends while it is published starts no process.** A panic of the application's
  error handler in OpenTelemetry's setter (see the limit above; the setter runs on the goroutine of `Run`), a `panic(nil)` or `runtime.Goexit` stops
  every prepared process again (the addresses are released, what the server
  published is retired) before it goes on to the caller of `Run`. A context that has
  ended by the time publishing returns, also one that ended while the server waited
  for another to install a global, gets the same rollback and no `Process.Run`.
- **A layer that finishes after the call was answered still reports.** An
  interceptor passed as a server option that gives up and returns while the layers
  inside it run on no longer loses their span and metric: they report with the error
  they end with.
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
