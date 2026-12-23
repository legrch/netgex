package telemetry

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"

	"github.com/legrch/netgex/config"
)

// export is one request of an OTLP HTTP exporter.
type export struct {
	header http.Header
	body   string
}

// otlpEndpoint keeps the exports by the path they were sent to.
type otlpEndpoint struct {
	mu      sync.Mutex
	exports map[string][]export
}

func newOTLPEndpoint(t *testing.T) (e *otlpEndpoint, address string) {
	t.Helper()
	e = &otlpEndpoint{exports: map[string][]export{}}
	server := httptest.NewServer(e)
	t.Cleanup(server.Close)
	return e, strings.TrimPrefix(server.URL, "http://")
}

func (e *otlpEndpoint) ServeHTTP(_ http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.exports[r.URL.Path] = append(e.exports[r.URL.Path], export{r.Header.Clone(), string(body)})
}

// sent is everything that was exported to path.
func (e *otlpEndpoint) sent(path string) []export {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]export(nil), e.exports[path]...)
}

func (e *otlpEndpoint) saw(path, text string) bool {
	for _, x := range e.sent(path) {
		if strings.Contains(x.body, text) {
			return true
		}
	}
	return false
}

// recordAndStop runs a server with cfg, records one span and one count through the
// OpenTelemetry globals, as an application does, and stops it, which flushes.
func recordAndStop(t *testing.T, cfg *config.Config) {
	t.Helper()
	setGlobals(t)
	cfg.Telemetry.Logging.Enabled = false
	s := NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), cfg, prometheus.NewRegistry())
	require.NoError(t, s.PreRun(context.Background()))
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	s.Publish(context.Background())

	_, span := otel.Tracer("app").Start(context.Background(), "app-span")
	span.End()
	counter, err := otel.Meter("app").Int64Counter("app.count")
	require.NoError(t, err)
	counter.Add(context.Background(), 1)

	require.NoError(t, s.Shutdown(context.Background()))
}

const (
	tracesPath  = "/v1/traces"
	metricsPath = "/v1/metrics"
)

// Each signal is exported when its backend or switch says so, and only then.
func TestService_ExportsTheSignalsThatAreOn(t *testing.T) {
	unified := func(traces, metrics bool) func(*config.Config, string) {
		return func(cfg *config.Config, address string) {
			cfg.Telemetry.OTEL.Enabled = true
			cfg.Telemetry.OTEL.Endpoint = address
			cfg.Telemetry.OTEL.Insecure = true
			cfg.Telemetry.OTEL.SampleRate = 1
			cfg.Telemetry.OTEL.TracesEnabled = traces
			cfg.Telemetry.OTEL.MetricsEnabled = metrics
		}
	}
	separate := func(tracing, metrics string) func(*config.Config, string) {
		return func(cfg *config.Config, address string) {
			cfg.Telemetry.Tracing.Enabled = tracing != ""
			cfg.Telemetry.Tracing.Backend = tracing
			cfg.Telemetry.Tracing.Endpoint = address
			cfg.Telemetry.Tracing.Insecure = true
			cfg.Telemetry.Tracing.SampleRate = 1
			cfg.Telemetry.Metrics.Enabled = metrics != ""
			cfg.Telemetry.Metrics.Backend = metrics
			cfg.Telemetry.Metrics.Endpoint = address
			cfg.Telemetry.Metrics.Insecure = true
		}
	}
	for _, tc := range []struct {
		name            string
		configure       func(*config.Config, string)
		traces, metrics bool
	}{
		{"unified both", unified(true, true), true, true},
		{"unified traces", unified(true, false), true, false},
		{"unified metrics", unified(false, true), false, true},
		{"otlp both", separate("otlp", "otlp"), true, true},
		{"jaeger traces", separate("jaeger", ""), true, false},
		{"prometheus metrics", separate("", "prometheus"), false, false},
		{"nothing", separate("", ""), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			endpoint, address := newOTLPEndpoint(t)
			cfg := config.NewConfig()
			cfg.ServiceName = "orders"
			tc.configure(cfg, address)

			t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/json") // which only the exporter of the spans reads

			recordAndStop(t, cfg)

			assert.Equal(t, tc.traces, endpoint.saw(tracesPath, "app-span"), "traces")
			assert.Equal(t, tc.metrics, endpoint.saw(metricsPath, "app.count"), "metrics")
			for _, sent := range append(endpoint.sent(tracesPath), endpoint.sent(metricsPath)...) {
				assert.Equal(t, "application/x-protobuf", sent.header.Get("Content-Type"))
			}
			// The exports name the service they are of
			if tc.traces {
				assert.True(t, endpoint.saw(tracesPath, "orders"))
			}
			if tc.metrics {
				assert.True(t, endpoint.saw(metricsPath, "orders"))
			}
		})
	}
}

// The configured headers, a collector's credentials for one, go with every export.
// A pair without "=" is left out; a value may contain one.
func TestService_OTELHeadersAreSentWithEveryExport(t *testing.T) {
	endpoint, address := newOTLPEndpoint(t)
	cfg := config.NewConfig()
	cfg.Telemetry.OTEL.Enabled = true
	cfg.Telemetry.OTEL.Endpoint = address
	cfg.Telemetry.OTEL.Insecure = true
	cfg.Telemetry.OTEL.SampleRate = 1
	cfg.Telemetry.OTEL.TracesEnabled = true
	cfg.Telemetry.OTEL.MetricsEnabled = true
	cfg.Telemetry.OTEL.Headers = "x-api-key = secret== , malformed, x-tenant=a"

	recordAndStop(t, cfg)

	for _, path := range []string{tracesPath, metricsPath} {
		exports := endpoint.sent(path)
		require.NotEmpty(t, exports, path)
		for _, x := range exports {
			assert.Equal(t, "secret==", x.header.Get("X-Api-Key"), path)
			assert.Equal(t, "a", x.header.Get("X-Tenant"), path)
			assert.Empty(t, x.header.Values("Malformed"), path)
		}
	}
}
