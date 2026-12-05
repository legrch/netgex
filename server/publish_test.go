package server

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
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

const publishChild = "NETGEX_PUBLISH_PANIC_CHILD"

// The error handler of the application runs inside OpenTelemetry's setter for the
// first meter provider, and may panic. A panic while the telemetry is published
// leaves every process prepared and the listeners bound: they are stopped again, and
// what the server had published is retired, before the panic goes on to the caller of
// Run. It runs in a process of its own, because only the first provider ever set
// reports the instruments that were taken before.
func TestServer_PanicWhilePublishingRollsTheStartBack(t *testing.T) {
	if os.Getenv(publishChild) == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestServer_PanicWhilePublishingRollsTheStartBack$",
			"-test.count=1", "-test.v", "-test.timeout=60s")
		cmd.Env = append(os.Environ(), publishChild+"=1")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		assert.Contains(t, string(out), "--- PASS: TestServer_PanicWhilePublishingRollsTheStartBack ", "the child did not run the test")
		return
	}

	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(error) { panic("error handler of the application") }))
	_, _ = otel.Meter("package").Int64Counter("an invalid name") // reported when the first provider is set

	endpoint := httptest.NewServer(&collector{})
	t.Cleanup(endpoint.Close)
	worker := new(lifecycle)
	srv := newRunServer(t, worker)
	WithTelemetry()(srv)
	WithOTEL(strings.TrimPrefix(endpoint.URL, "http://"), true)(srv)
	addresses := []string{srv.cfg.GRPCAddress, srv.cfg.HTTPAddress, srv.cfg.MetricsAddress}

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_ = srv.Run(context.Background())
	}()

	require.Equal(t, "error handler of the application", recovered, "the panic did not reach the caller of Run")
	assert.True(t, worker.stopped.Load(), "the prepared process was not stopped")
	assert.False(t, worker.started.Load(), "a process was started")
	for _, address := range addresses {
		l, err := net.Listen("tcp", address)
		require.NoError(t, err, "the listener of %s was left open", address)
		require.NoError(t, l.Close())
	}
	assert.False(t, recordsSpans(), "the providers of the server that did not start are still published")
}
