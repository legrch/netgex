# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added
- None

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