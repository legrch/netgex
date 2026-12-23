package telemetry

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/legrch/netgex/config"
)

// The logger the application gave is kept, gets the service attributes and, with
// the global backend only, becomes the default one. Switched off, logging leaves
// both as they were.
func TestService_LoggingSwitch(t *testing.T) {
	const attributes = "service=orders version=1.2.3 environment=staging"
	for _, tc := range []struct {
		name           string
		enabled        bool
		backend        string
		wantAttributes bool
		wantDefault    bool
	}{
		{"disabled", false, backendGlobal, false, false},
		{"stdout", true, "stdout", true, false},
		{"global", true, backendGlobal, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			known := setGlobals(t)
			cfg := config.NewConfig()
			cfg.ServiceName, cfg.ServiceVersion, cfg.Environment = "orders", "1.2.3", "staging"
			cfg.Telemetry.Logging.Enabled = tc.enabled
			cfg.Telemetry.Logging.Backend = tc.backend
			// The logger was given, so no file of its own is opened
			cfg.Telemetry.Logging.FilePath = filepath.Join(t.TempDir(), "never.log")
			var out strings.Builder
			s := NewService(slog.New(slog.NewTextHandler(&out, nil)), cfg, prometheus.NewRegistry())
			require.NoError(t, s.PreRun(context.Background()))
			t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
			s.Publish(context.Background())

			out.Reset()
			s.logger.Info("from the service")
			assert.Equal(t, tc.wantAttributes, strings.Contains(out.String(), attributes), out.String())

			out.Reset()
			slog.Default().Info("from the application")
			if tc.wantDefault {
				assert.Contains(t, out.String(), "from the application")
				assert.Contains(t, out.String(), attributes)
			} else {
				assert.Same(t, known.logger, slog.Default())
				assert.Empty(t, out.String())
			}
			assert.NoFileExists(t, cfg.Telemetry.Logging.FilePath)
		})
	}
}
