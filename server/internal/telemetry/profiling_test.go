package telemetry

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pyroscope "github.com/grafana/pyroscope-go"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/legrch/netgex/config"
	"github.com/legrch/netgex/internal/testkit"
)

func profilingService(t *testing.T, backend, endpoint string) *Service {
	t.Helper()
	cfg := config.NewConfig()
	cfg.ServiceName, cfg.ServiceVersion, cfg.Environment = "orders", "1.2.3", "staging"
	cfg.Telemetry.Logging.Enabled = false
	cfg.Telemetry.Profiling.Enabled = true
	cfg.Telemetry.Profiling.Backend = backend
	cfg.Telemetry.Profiling.Endpoint = endpoint
	// cpu stays in: without it pyroscope's Flush, which the test uses, never returns
	cfg.Telemetry.Profiling.Types = "cpu,goroutine"
	return NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), cfg, prometheus.NewRegistry())
}

// Both names of the backend start a profiler that sends to the configured address,
// under the name of the service and tagged with its version and environment.
func TestService_ProfilesAreSentToTheEndpoint(t *testing.T) {
	for _, backend := range []string{"pyroscope", "phlare"} {
		t.Run(backend, func(t *testing.T) {
			names := make(chan string, 16)
			server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				select {
				case names <- r.URL.Query().Get("name"):
				default:
				}
			}))
			t.Cleanup(server.Close)
			s := profilingService(t, backend, server.URL)
			require.NoError(t, s.PreRun(context.Background()))
			t.Cleanup(func() {
				assert.NoError(t, s.Shutdown(context.Background()))
				assert.NoError(t, s.Shutdown(context.Background()), "the second stop")
			})

			profiler, ok := s.profiler.(*pyroscope.Profiler)
			require.True(t, ok, "no profiler was started")
			profiler.Flush(true) // rather than wait for the next upload

			name := testkit.Receive(t, names)
			assert.Contains(t, name, "orders")
			assert.Contains(t, name, "version=1.2.3")
			assert.Contains(t, name, "environment=staging")
		})
	}
}

// These backends are accepted and start no profiler of their own.
func TestService_ProfilingBackendsWithoutAProfiler(t *testing.T) {
	for _, backend := range []string{"pprof", backendOTLP, "none"} {
		t.Run(backend, func(t *testing.T) {
			s := profilingService(t, backend, "")
			require.NoError(t, s.PreRun(context.Background()))
			assert.Nil(t, s.profiler)
			require.NoError(t, s.Shutdown(context.Background()))
		})
	}
}

// "none" is the default backend of tracing: turning tracing on alone must not stop the
// server from starting.
func TestService_BackendNone(t *testing.T) {
	cfg := config.NewConfig()
	cfg.Telemetry.Tracing.Enabled = true
	cfg.Telemetry.Metrics.Enabled = true
	cfg.Telemetry.Metrics.Backend = "none"
	s := NewService(testkit.QuietLogger(), cfg, prometheus.NewRegistry())
	require.NoError(t, s.PreRun(context.Background()))
	assert.Nil(t, s.tracer)
	assert.Nil(t, s.meter)
	require.NoError(t, s.Shutdown(context.Background()))

	cfg.Telemetry.Metrics.Backend = "other"
	s = NewService(testkit.QuietLogger(), cfg, prometheus.NewRegistry())
	require.ErrorContains(t, s.PreRun(context.Background()), "unsupported metrics backend: other")
}

func TestService_ProfilerThatCannotStartFailsPreRun(t *testing.T) {
	for _, endpoint := range []string{"http://[::1", "localhost:4040", "", "ftp://user:secret@host"} {
		s := profilingService(t, "pyroscope", endpoint)
		err := s.PreRun(context.Background())
		require.ErrorIs(t, err, errProfilingEndpoint, endpoint)
		assert.NotContains(t, err.Error(), "secret")
		assert.Nil(t, s.profiler)
		require.NoError(t, s.Shutdown(context.Background()))
	}
}

// The credentials of the URL go with an upload, and not into the log.
func TestService_ProfilerCredentials(t *testing.T) {
	credentials := make(chan string, 16)
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		user, password, _ := r.BasicAuth()
		select {
		case credentials <- user + " " + password:
		default:
		}
	}))
	t.Cleanup(server.Close)
	s := profilingService(t, "pyroscope", strings.Replace(server.URL, "http://", "http://user:s%2Fcret@", 1))
	var lines bytes.Buffer
	s.logger = slog.New(slog.NewTextHandler(&lines, &slog.HandlerOptions{Level: slog.LevelDebug}))
	require.NoError(t, s.PreRun(context.Background()))
	profiler, ok := s.profiler.(*pyroscope.Profiler)
	require.True(t, ok)
	profiler.Flush(true)
	assert.Equal(t, "user s/cret", testkit.Receive(t, credentials))
	require.NoError(t, s.Shutdown(context.Background()))
	assert.Contains(t, lines.String(), "endpoint="+server.URL)
	assert.NotContains(t, lines.String(), "cret")
}

type stuckProvider struct{}

func (stuckProvider) Shutdown(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }

// The server waits for the close timeout and two seconds: a profiler that hangs too must
// not take more than the providers do.
func TestService_StopHasOneBudget(t *testing.T) {
	profiler := &countingProfiler{entered: make(chan struct{}), released: make(chan struct{})}
	t.Cleanup(func() { close(profiler.released) })
	s := profilingService(t, "none", "")
	s.tracer, s.meter, s.profiler = stuckProvider{}, stuckProvider{}, profiler
	const closeTimeout = 1100 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	begin := time.Now()
	require.ErrorContains(t, s.Shutdown(ctx), "profiler shutdown")
	assert.Less(t, time.Since(begin), closeTimeout+shutdownGrace+shutdownGrace/2)
}

// The profiler takes no context, and an upload may hang.
func TestService_StopDoesNotWaitForAStuckProfiler(t *testing.T) {
	profiler := &countingProfiler{entered: make(chan struct{}), released: make(chan struct{})}
	t.Cleanup(func() { close(profiler.released) })
	s := profilingService(t, "none", "")
	s.profiler = profiler
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // which leaves the grace
	err := s.Shutdown(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "profiler shutdown")
}

type countingProfiler struct {
	stops    atomic.Int32
	entered  chan struct{}
	released chan struct{}
}

func (p *countingProfiler) Stop() error {
	if p.stops.Add(1) == 1 {
		close(p.entered)
	}
	<-p.released
	return nil
}

func TestService_ConcurrentShutdownsStopTheProfilerOnce(t *testing.T) {
	profiler := &countingProfiler{entered: make(chan struct{}), released: make(chan struct{})}
	s := profilingService(t, "none", "")
	s.profiler = profiler
	first := make(chan error, 1)
	go func() { first <- s.Shutdown(context.Background()) }()
	testkit.Receive(t, profiler.entered)

	second := make(chan error, 1)
	go func() { second <- s.Shutdown(context.Background()) }()
	require.NoError(t, testkit.Receive(t, second)) // while the first is still stopping it
	close(profiler.released)
	require.NoError(t, testkit.Receive(t, first))
	assert.EqualValues(t, 1, profiler.stops.Load())
}

// What the profiler says, its upload failures for one, reaches the service's
// logger at the matching level.
func TestPyroscopeLoggerLevels(t *testing.T) {
	handler := &recordingHandler{}
	logger := newPyroscopeLogger(slog.New(handler))

	logger.Errorf("upload %d failed", 1)
	logger.Infof("upload %d done", 2)
	logger.Debugf("upload %d queued", 3)

	require.Len(t, handler.records, 3)
	for i, want := range []struct {
		level   slog.Level
		message string
	}{
		{slog.LevelError, "upload 1 failed"},
		{slog.LevelInfo, "upload 2 done"},
		{slog.LevelDebug, "upload 3 queued"},
	} {
		assert.Equal(t, want.level, handler.records[i].Level)
		assert.Equal(t, want.message, handler.records[i].Message)
	}
}

type recordingHandler struct{ records []slog.Record }

func (*recordingHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *recordingHandler) Handle(_ context.Context, record slog.Record) error { //nolint:gocritic // slog.Handler fixes the signature.
	h.records = append(h.records, record)
	return nil
}

func (h *recordingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recordingHandler) WithGroup(string) slog.Handler      { return h }

func TestParseProfileTypes(t *testing.T) {
	cpu := []pyroscope.ProfileType{pyroscope.ProfileCPU}
	for _, tc := range []struct {
		types string
		want  []pyroscope.ProfileType
	}{
		{"", cpu},
		{"nothing,known", cpu},
		{"cpu,heap", []pyroscope.ProfileType{pyroscope.ProfileCPU, pyroscope.ProfileAllocObjects}},
		{" alloc , goroutine,bogus", []pyroscope.ProfileType{pyroscope.ProfileAllocSpace, pyroscope.ProfileGoroutines}},
		{"mutex,block", []pyroscope.ProfileType{pyroscope.ProfileMutexCount, pyroscope.ProfileBlockCount}},
	} {
		t.Run(tc.types, func(t *testing.T) {
			assert.Equal(t, tc.want, parseProfileTypes(tc.types))
		})
	}
}
