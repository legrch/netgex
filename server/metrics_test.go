package server

import (
	"io"
	"net/http"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
		r := start(t, WithMetricsBackend("prometheus", ""))
		code, body := get(t, r.metricsURL+"/metrics")
		assert.Equal(t, http.StatusOK, code)
		assert.Contains(t, body, "app_business_total")
		require.NoError(t, r.stop(t))
	}
}
