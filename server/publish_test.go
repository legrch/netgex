package server

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// A caller that gives up while the telemetry is being published, here in the line
// the server writes once the logger is the default, gets the start rolled back, and
// no process is started.
func TestServer_ContextCanceledWhilePublishingStartsNoProcess(t *testing.T) {
	restoreGlobals(t)
	worker := new(lifecycle)
	srv := newRunServer(t, worker)
	srv.telemetryEnabled = true
	srv.cfg.Telemetry.Logging.Enabled = true
	srv.cfg.Telemetry.Logging.Backend = "global"

	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	srv.logger = slog.New(onMessage{
		Handler: slog.NewTextHandler(io.Discard, nil),
		message: "setting logger as global default",
		run:     func() { once.Do(func() { close(entered); <-release }) },
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- srv.Run(ctx) }()
	receive(t, entered)
	cancel()
	close(release)

	require.NoError(t, receive(t, result))
	assert.True(t, worker.prepared.Load(), "the process was not prepared, which this test needs")
	assert.False(t, worker.started.Load(), "a process was started after the context had ended")
	assert.True(t, worker.stopped.Load(), "the prepared process was not rolled back")
}

// A publication that does not return, by a panic or by runtime.Goexit, leaves every
// process prepared: they are stopped again before it goes on.
func TestServer_PublishThatDoesNotReturnStopsEveryPreparedProcess(t *testing.T) {
	for name, publish := range map[string]func(context.Context){
		"panic":  func(context.Context) { panic("publishing") },
		"Goexit": func(context.Context) { goruntime.Goexit() },
	} {
		t.Run(name, func(t *testing.T) {
			worker := new(lifecycle)
			srv := newRunServer(t, worker)
			srv.logger = quietLogger()

			result := make(chan any, 1)
			go func() {
				var panicked any
				defer func() { result <- panicked }()
				defer func() { panicked = recover() }()
				srv.publish(context.Background(), []Process{worker}, publish)
			}()
			recovered := receive(t, result)

			if name == "panic" {
				assert.Equal(t, "publishing", recovered, "the panic did not go on")
			}
			assert.True(t, worker.stopped.Load(), "the prepared process was not stopped")
		})
	}
}

// goexiting is a log handler that ends the goroutine it is called on, as a handler
// that calls runtime.Goexit does, for the records it is told to.
type goexiting struct {
	slog.Handler
	when func(slog.Record) bool
}

func (h goexiting) Handle(ctx context.Context, record slog.Record) error { //nolint:gocritic // slog.Handler takes the record by value
	if h.when(record) {
		goruntime.Goexit()
	}
	return h.Handler.Handle(ctx, record)
}

func (h goexiting) WithAttrs(attrs []slog.Attr) slog.Handler {
	h.Handler = h.Handler.WithAttrs(attrs)
	return h
}

// registrarPanicking registers on the gRPC server by panicking, as code of the
// application may.
type registrarPanicking struct{}

func (registrarPanicking) RegisterGRPC(*grpc.Server) { panic("registration") }

func (registrarPanicking) RegisterHTTP(context.Context, *runtime.ServeMux, string, []grpc.DialOption) error {
	return nil
}

// runRecovering runs the server on a goroutine, and reports what it panicked with,
// whether the goroutine ended, and whether it ended with a panic or in another way.
func runRecovering(t *testing.T, srv *Server) (recovered any) {
	t.Helper()
	result := make(chan any, 1)
	go func() {
		var panicked any
		defer func() { result <- panicked }() // also when the goroutine is ended by Goexit
		defer func() { panicked = recover() }()
		_ = srv.Run(context.Background())
	}()
	return receive(t, result)
}

// assertPortsFree checks that the addresses can be bound again.
func assertPortsFree(t *testing.T, addresses ...string) {
	t.Helper()
	for _, address := range addresses {
		l, err := net.Listen("tcp", address)
		if assert.NoError(t, err, "the listener of %s was left open", address) {
			require.NoError(t, l.Close())
		}
	}
}

// A start that fails after some of the servers have bound their addresses gives
// them back whatever the log handler of the application does: it ends the goroutine
// of the rollback, for the records of errors, with runtime.Goexit. The gRPC server
// panics in its registration after the metrics server has bound its address.
func TestServer_RollbackDoesNotDependOnTheLogHandlerReturning(t *testing.T) {
	srv := newRunServer(t, new(lifecycle))
	WithServices(registrarPanicking{})(srv)
	srv.logger = slog.New(goexiting{
		Handler: slog.NewTextHandler(io.Discard, nil),
		when:    func(r slog.Record) bool { return r.Level >= slog.LevelError },
	})

	recovered := runRecovering(t, srv)

	assert.Equal(t, "registration", recovered, "the panic did not reach the caller of Run")
	assertPortsFree(t, srv.cfg.GRPCAddress, srv.cfg.HTTPAddress, srv.cfg.MetricsAddress)
}

// The same for a start that ends while the telemetry is published: the log handler
// ends the goroutine of Publish, and the rollback, which logs an error, goes on.
func TestServer_PublishRollbackDoesNotDependOnTheLogHandlerReturning(t *testing.T) {
	restoreGlobals(t)
	endpoint := httptest.NewServer(&collector{})
	t.Cleanup(endpoint.Close)
	worker := new(lifecycle)
	srv := newRunServer(t, worker)
	WithTelemetry()(srv)
	WithOTEL(strings.TrimPrefix(endpoint.URL, "http://"), true)(srv)
	srv.cfg.Telemetry.Logging.Enabled = true
	srv.cfg.Telemetry.Logging.Backend = "global"
	srv.logger = slog.New(goexiting{
		Handler: slog.NewTextHandler(io.Discard, nil),
		when: func(r slog.Record) bool {
			return r.Level >= slog.LevelError || r.Message == "setting logger as global default"
		},
	})

	recovered := runRecovering(t, srv)

	assert.Nil(t, recovered, "the goroutine was not ended by the handler, which this test needs")
	assert.True(t, worker.stopped.Load(), "the prepared process was not stopped")
	assert.False(t, worker.started.Load(), "a process was started")
	assertPortsFree(t, srv.cfg.GRPCAddress, srv.cfg.HTTPAddress, srv.cfg.MetricsAddress)
	assert.False(t, recordsSpans(), "the providers of the server that did not start are still published")
}

// A stop gives every address back whatever the log handler does as each server says
// it is shutting down: it ends the goroutine of the shutdown with runtime.Goexit.
// Each server releases its listener before it logs.
func TestServer_StopDoesNotDependOnTheLogHandlerReturning(t *testing.T) {
	logger := slog.New(goexiting{
		Handler: slog.NewTextHandler(io.Discard, nil),
		when:    func(r slog.Record) bool { return strings.HasPrefix(r.Message, "shutting down ") },
	})
	pprofAddress := freeAddress(t)
	r := start(t, WithLogger(logger), WithPprof(true), WithPprofAddress(pprofAddress), WithServices(calls{func() error { return nil }}))
	grpcAddress, httpAddress, metricsAddress := r.grpcAddress, strings.TrimPrefix(r.httpURL, "http://"),
		strings.TrimPrefix(r.metricsURL, "http://")

	_ = r.stop(t)

	assertPortsFree(t, grpcAddress, httpAddress, metricsAddress, pprofAddress)
}
