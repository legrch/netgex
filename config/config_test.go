package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewConfig(t *testing.T) {
	// Act
	cfg := NewConfig()

	// Assert
	assert.Equal(t, "info", cfg.LogLevel, "default log level should be 'info'")
	assert.Equal(t, 10*time.Second, cfg.CloseTimeout, "default close timeout should be 10s")
	assert.Equal(t, ":9090", cfg.GRPCAddress, "default gRPC address should be ':9090'")
	assert.Equal(t, ":8080", cfg.HTTPAddress, "default HTTP address should be ':8080'")
	assert.Equal(t, ":9091", cfg.MetricsAddress, "default metrics address should be ':9091'")
	assert.Equal(t, ":6060", cfg.PprofAddress, "default pprof address should be ':6060'")
	assert.True(t, cfg.ReflectionEnabled, "reflection should be enabled by default")
	assert.True(t, cfg.HealthCheckEnabled, "health check should be enabled by default")
	assert.True(t, cfg.SwaggerEnabled, "swagger should be enabled by default")
	assert.Equal(t, "./api", cfg.SwaggerDir, "default swagger dir should be './api'")
	assert.Equal(t, "/", cfg.SwaggerBasePath, "default swagger base path should be '/'")
}

func TestLoadFromEnv(t *testing.T) {
	tests := []struct {
		name     string
		envVars  map[string]string
		validate func(*testing.T, *Config)
	}{
		{
			name:    "default values when env vars not set",
			envVars: map[string]string{},
			validate: func(t *testing.T, cfg *Config) {
				assert.Equal(t, "info", cfg.LogLevel)
				assert.Equal(t, 10*time.Second, cfg.CloseTimeout)
				assert.Equal(t, ":9090", cfg.GRPCAddress)
			},
		},
		{
			name: "custom values from env vars",
			envVars: map[string]string{
				"TEST_LOG_LEVEL":       "debug",
				"TEST_CLOSE_TIMEOUT":   "5s",
				"TEST_GRPC_ADDRESS":    ":50051",
				"TEST_HTTP_ADDRESS":    ":8081",
				"TEST_SWAGGER_DIR":     "/custom/swagger",
				"TEST_SWAGGER_ENABLED": "false",

				"TEST_GRPC_RECOVERY_DISABLED": "true",
				"TEST_GRPC_REQUEST_LOGGING":   "true",
				"TEST_SPLASH_DISABLED":        "true",

				"TEST_TRACING_ENABLED":                "true",
				"TRACING_BACKEND":                     "otlp",
				"TEST_TRACING_BACKEND":                "jaeger",
				"METRICS_BACKEND":                     "otlp",
				"TEST_OTEL_BATCH_TIMEOUT":             "7s",
				"TEST_LOGGING_BACKEND":                "global",
				"TEST_PROFILING_TYPES":                "cpu",
				"TEST_METRICS_PATH":                   "/short",
				"TEST_TELEMETRY_METRICS_METRICS_PATH": "/long",
				"TEST_TELEMETRY_METRICS_METRICS_PORT": "9999",
			},
			validate: func(t *testing.T, cfg *Config) {
				assert.True(t, cfg.RecoveryDisabled)
				assert.True(t, cfg.RequestLogging)
				assert.True(t, cfg.SplashDisabled)
				telemetry := NewConfig().Telemetry
				telemetry.Tracing.Enabled = true
				telemetry.Tracing.Backend = "jaeger"
				telemetry.Metrics.Backend = "otlp"
				telemetry.Metrics.Path = "/long"
				telemetry.Metrics.Port = 9999
				telemetry.OTEL.BatchTimeout = 7 * time.Second
				telemetry.Logging.Backend = "global"
				telemetry.Profiling.Types = "cpu"
				assert.Equal(t, telemetry, cfg.Telemetry)
				assert.Equal(t, "debug", cfg.LogLevel)
				assert.Equal(t, 5*time.Second, cfg.CloseTimeout)
				assert.Equal(t, ":50051", cfg.GRPCAddress)
				assert.Equal(t, ":8081", cfg.HTTPAddress)
				assert.Equal(t, "/custom/swagger", cfg.SwaggerDir)
				assert.False(t, cfg.SwaggerEnabled)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup environment
			for k, v := range tt.envVars {
				t.Setenv(k, v)
			}

			// Act
			cfg, err := LoadFromEnv("TEST")

			// Assert
			require.NoError(t, err)
			tt.validate(t, cfg)
		})
	}
}

// Kubernetes sets METRICS_PORT=tcp://… for a Service with the name "metrics".
func TestLoadFromEnv_IgnoresWhatAPrefixedNameReplaces(t *testing.T) {
	t.Setenv("METRICS_PORT", "tcp://10.0.0.1:9091")
	_, err := LoadFromEnv("test")
	require.ErrorContains(t, err, "METRICS_PORT")
	for _, name := range []string{"TEST_METRICS_PORT", "TEST_TELEMETRY_METRICS_METRICS_PORT"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, "9999")
			cfg, err := LoadFromEnv("test")
			require.NoError(t, err)
			assert.Equal(t, 9999, cfg.Telemetry.Metrics.Port)
		})
	}
}

// Without variables the defaults in the tags are those of NewConfig.
func TestLoadFromEnv_WithoutPrefix(t *testing.T) {
	cfg, err := LoadFromEnv("")
	require.NoError(t, err)
	assert.Equal(t, NewConfig(), cfg)

	t.Setenv("GRPC_ADDRESS", ":1")
	t.Setenv("OTEL_ENABLED", "true")
	cfg, err = LoadFromEnv("")
	require.NoError(t, err)
	assert.Equal(t, ":1", cfg.GRPCAddress)
	assert.True(t, cfg.Telemetry.OTEL.Enabled)
}

func TestLoadFromEnv_InvalidFormat(t *testing.T) {
	// Setup environment with invalid format
	t.Setenv("TEST_CLOSE_TIMEOUT", "invalid")

	// Act
	_, err := LoadFromEnv("TEST")

	// Assert
	require.Error(t, err)
	assert.Contains(t, err.Error(), "CLOSE_TIMEOUT")
}
