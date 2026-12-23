package telemetry

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"

	"github.com/legrch/netgex/config"
	"github.com/legrch/netgex/internal/testkit"
)

// Only Prometheus metrics are recorded by interceptors.
func TestService_NoMetricsInterceptorsForAnotherBackend(t *testing.T) {
	s, _ := metricsService(t)
	s.config.Telemetry.Metrics.Backend = backendOTLP

	assert.Empty(t, s.GetUnaryInterceptors())
	assert.Empty(t, s.GetStreamInterceptors())
}

func TestService_OTLPMetricsReachTheEndpoint(t *testing.T) {
	resetProcess()
	endpoint, address := newOTLPEndpoint(t)
	cfg := config.NewConfig()
	cfg.Telemetry.Metrics = config.MetricsConfig{Enabled: true, Backend: backendOTLP, Endpoint: address, Insecure: true}
	s := NewService(testkit.QuietLogger(), cfg, prometheus.NewRegistry())
	require.NoError(t, s.PreRun(t.Context()))
	s.Publish(t.Context())
	counter, err := otel.Meter("test").Int64Counter("orders")
	require.NoError(t, err)
	counter.Add(t.Context(), 1)

	require.NoError(t, s.Shutdown(t.Context()))

	assert.True(t, endpoint.saw("/v1/metrics", "orders"))
}
