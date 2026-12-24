package telemetry

import (
	"bytes"
	"context"
	"encoding/pem"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/legrch/netgex/config"
	"github.com/legrch/netgex/internal/testkit"
)

func TestSignalURL(t *testing.T) {
	for _, tt := range []struct {
		endpoint string
		insecure bool
		want     string
		err      error
	}{
		{"host:4318", true, "http://host:4318/v1/traces", nil},
		{"host:4318", false, "https://host:4318/v1/traces", nil},
		{" host:4318 ", true, "http://host:4318/v1/traces", nil},
		{"[::1]:4318", true, "http://[::1]:4318/v1/traces", nil},
		{"", true, "http://localhost:4318/v1/traces", nil},
		{"http://host:4318", true, "http://host:4318/v1/traces", nil},
		{"https://host", true, "https://host/v1/traces", nil},
		{"HTTPS://host/otlp/", false, "https://host/otlp/v1/traces", nil},
		{"https://host/v1/traces", false, "https://host/v1/traces", nil},
		{"http://host:4318", false, "", errInsecure},
		{"grpc://host:4317", true, "", errEndpoint},
		{"https://user:secret@host", false, "", errEndpoint},
		{"user:secret@host:4318", false, "", errEndpoint},
		{"https://", false, "", errEndpoint},
		{"host:port", false, "", errEndpoint},
		{"https://host/otlp?key=secret", false, "", errEndpoint},
		{"https://host/#secret", false, "", errEndpoint},
		{"https://host/otlp/v1/metrics", false, "https://host/otlp/v1/traces", nil},
	} {
		got, err := signalURL(tt.endpoint, tt.insecure, "traces")
		assert.Equal(t, tt.want, got, "%q, insecure %t", tt.endpoint, tt.insecure)
		assert.Equal(t, tt.err, err, "%q, insecure %t", tt.endpoint, tt.insecure)
	}
}

// each returns the configurations of the two ways to export to an endpoint.
func each(endpoint string, insecure bool) map[string]*config.Config {
	unified, separate := config.NewConfig(), config.NewConfig()
	otel := &unified.Telemetry.OTEL
	otel.Enabled, otel.Endpoint, otel.Insecure = true, endpoint, insecure
	tracing, metrics := &separate.Telemetry.Tracing, &separate.Telemetry.Metrics
	tracing.Enabled, tracing.Backend, tracing.Endpoint, tracing.Insecure = true, "otlp", endpoint, insecure
	metrics.Enabled, metrics.Backend, metrics.Endpoint, metrics.Insecure = true, "otlp", endpoint, insecure
	return map[string]*config.Config{"unified": unified, "separate": separate}
}

func TestService_ExportsToAURLWithAPath(t *testing.T) {
	endpoint, address := newOTLPEndpoint(t)
	for name, cfg := range each("http://"+address+"/"+t.Name(), true) {
		t.Run(name, func(t *testing.T) {
			before := len(endpoint.sent("/TestService_ExportsToAURLWithAPath" + tracesPath))
			recordAndStop(t, cfg)
			assert.Greater(t, len(endpoint.sent("/TestService_ExportsToAURLWithAPath"+tracesPath)), before)
			assert.True(t, endpoint.saw("/TestService_ExportsToAURLWithAPath"+metricsPath, "app.count"))
		})
	}
}

// The SDK reads variables of its own, which must not make a secure connection plain.
func TestService_StaysSecureWhateverTheEnvironmentSays(t *testing.T) {
	endpoint, address := newOTLPEndpoint(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://"+address+"/base")
	t.Setenv("OTEL_EXPORTER_OTLP_INSECURE", "true")
	for name, cfg := range each(address, false) {
		t.Run(name, func(t *testing.T) {
			s := NewService(testkit.QuietLogger(), cfg, prometheus.NewRegistry())
			require.NoError(t, s.PreRun(context.Background()))
			_, span := s.traces.Tracer("app").Start(context.Background(), "app-span")
			span.End()
			ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
			defer cancel()
			require.Error(t, s.Shutdown(ctx), "the endpoint has no TLS")
			endpoint.mu.Lock()
			defer endpoint.mu.Unlock()
			assert.Empty(t, endpoint.exports)
		})
	}
}

// A redirect takes the headers along, and with them the credentials.
func TestService_FollowsNoRedirectWithoutTLS(t *testing.T) {
	endpoint, address := newOTLPEndpoint(t)
	var redirected atomic.Int32
	front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirected.Add(1)
		http.Redirect(w, r, "http://"+address+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(front.Close)
	// The TLS settings of the SDK stay in use
	certificate := filepath.Join(t.TempDir(), "ca.pem")
	block := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: front.Certificate().Raw})
	require.NoError(t, os.WriteFile(certificate, block, 0o600))
	t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", certificate)

	for name, cfg := range each(front.URL, false) {
		t.Run(name, func(t *testing.T) {
			redirected.Store(0)
			s := NewService(testkit.QuietLogger(), cfg, prometheus.NewRegistry())
			require.NoError(t, s.PreRun(context.Background()))
			_, span := s.traces.Tracer("app").Start(context.Background(), "app-span")
			span.End()
			require.Error(t, s.Shutdown(context.Background()))
			assert.EqualValues(t, 2, redirected.Load(), "both signals reached the server with TLS")
			endpoint.mu.Lock()
			defer endpoint.mu.Unlock()
			assert.Empty(t, endpoint.exports)
		})
	}
}

func TestService_RefusesABadEndpoint(t *testing.T) {
	for name, cfg := range each("https://user:secret@host", false) {
		t.Run(name, func(t *testing.T) {
			for range 2 { // with the metrics alone too
				err := NewService(testkit.QuietLogger(), cfg, prometheus.NewRegistry()).PreRun(context.Background())
				require.ErrorIs(t, err, errEndpoint)
				assert.NotContains(t, err.Error(), "secret")
				cfg.Telemetry.OTEL.TracesEnabled = false
				cfg.Telemetry.Tracing.Enabled = false
			}
		})
	}
}

// A configuration built by hand has zeros here: the SDK would export without a pause
// for the first, and panics for a negative size.
func TestBatching(t *testing.T) {
	assert.Empty(t, batching(0, 0))
	assert.Empty(t, batching(-1, -time.Second))
	assert.Len(t, batching(10, time.Second), 2)

	endpoint, address := newOTLPEndpoint(t)
	for name, cfg := range each(address, true) {
		t.Run(name, func(t *testing.T) {
			cfg.Telemetry.OTEL.BatchSize, cfg.Telemetry.OTEL.BatchTimeout = -1, 0
			cfg.Telemetry.Tracing.BatchSize, cfg.Telemetry.Tracing.BatchTimeout = -1, 0
			recordAndStop(t, cfg)
			assert.True(t, endpoint.saw(tracesPath, "app-span"))
		})
	}
}

// OTLP over gRPC is not supported, and the setting for it says so in the log.
func TestService_ProtocolIsHTTP(t *testing.T) {
	endpoint, address := newOTLPEndpoint(t)
	cfg := each(address, true)["unified"]
	cfg.Telemetry.OTEL.Protocol = "grpc"
	var lines bytes.Buffer
	s := NewService(slog.New(slog.NewTextHandler(&lines, nil)), cfg, prometheus.NewRegistry())
	require.NoError(t, s.PreRun(context.Background()))
	_, span := s.traces.Tracer("app").Start(context.Background(), "app-span")
	span.End()
	require.NoError(t, s.Shutdown(context.Background()))
	assert.True(t, endpoint.saw(tracesPath, "app-span"))
	assert.Contains(t, lines.String(), "OTEL_PROTOCOL has no effect")
}
