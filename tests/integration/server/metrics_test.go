package server_test

import (
	"io"
	"net/http"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/legrch/netgex/config"
	"github.com/legrch/netgex/server"
)

func get(t *testing.T, url string) (code int, body string) {
	t.Helper()
	resp, err := noKeepAlive.Get(url) //nolint:noctx // bounded by the client timeout
	require.NoError(t, err)
	defer func() { require.NoError(t, resp.Body.Close()) }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(raw)
}

// One program must be able to run server after server, telemetry included, and
// still scrape the collectors the application keeps in the default registry.
func TestServer_RunsRepeatedlyInOneProcess(t *testing.T) {
	appCounter := prometheus.NewCounter(prometheus.CounterOpts{Name: "app_business_total", Help: "application metric"})
	require.NoError(t, prometheus.Register(appCounter))
	t.Cleanup(func() { prometheus.Unregister(appCounter) })

	for range 3 {
		r := start(t, server.WithMetricsBackend("prometheus", ""))
		code, body := get(t, r.metricsURL+"/metrics")
		assert.Equal(t, http.StatusOK, code)
		assert.Contains(t, body, "app_business_total")
		require.NoError(t, r.stop(t))
	}
}

// A custom METRICS_PATH is served by the metrics server, next to /metrics.
func TestServer_CustomMetricsPath(t *testing.T) {
	cfg := config.NewConfig()
	cfg.Telemetry.Metrics.Path = "/custom-metrics"
	r := startWith(t, cfg, server.WithMetricsBackend("prometheus", ""))

	for _, path := range []string{"/metrics", "/custom-metrics"} {
		code, body := get(t, r.metricsURL+path)
		assert.Equal(t, http.StatusOK, code, path)
		assert.Contains(t, body, "go_goroutines", path)
	}
	require.NoError(t, r.stop(t))
}
