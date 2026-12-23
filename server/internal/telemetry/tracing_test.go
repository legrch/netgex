package telemetry

import (
	"bytes"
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
	"google.golang.org/grpc"

	"github.com/legrch/netgex/config"
)

// collector records what an OTLP trace exporter sends to it.
type collector struct {
	mu       sync.Mutex
	received bytes.Buffer
}

func (c *collector) ServeHTTP(_ http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, _ = io.Copy(&c.received, r.Body)
}

func (c *collector) saw(method string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Contains(c.received.String(), method)
}

func startTracing(t *testing.T, unified bool) (*Service, *collector) {
	t.Helper()
	c := &collector{}
	endpoint := httptest.NewServer(c)
	t.Cleanup(endpoint.Close)
	address := strings.TrimPrefix(endpoint.URL, "http://")

	cfg := config.NewConfig()
	cfg.Telemetry.Logging.Enabled = false
	cfg.Telemetry.Tracing.Enabled = true
	cfg.Telemetry.Tracing.Backend = "otlp"
	cfg.Telemetry.Tracing.Endpoint = address
	cfg.Telemetry.OTEL.Enabled = unified
	cfg.Telemetry.OTEL.MetricsEnabled = false
	cfg.Telemetry.OTEL.Endpoint = address

	s := NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), cfg, prometheus.NewRegistry())
	s.Expect(map[string]grpc.ServiceInfo{"test.First": {Methods: []grpc.MethodInfo{
		{Name: "Early"}, {Name: "EarlyStream"}, {Name: "Late"}, {Name: "LateStream"},
	}}})
	require.NoError(t, s.PreRun(context.Background()))
	return s, c
}

// With OpenTelemetry traces turned off, a server has no exporter, so it must not
// record its calls with whatever provider another server made global.
func TestService_NoCallSpansWithoutAnExporter(t *testing.T) {
	cfg := config.NewConfig()
	cfg.Telemetry.Tracing.Enabled = true
	cfg.Telemetry.OTEL.Enabled = true
	cfg.Telemetry.OTEL.TracesEnabled = false
	s := NewService(slog.New(slog.NewTextHandler(io.Discard, nil)), cfg, prometheus.NewRegistry())

	assert.Empty(t, s.GetUnaryInterceptors())
	assert.Empty(t, s.GetStreamInterceptors())
}
