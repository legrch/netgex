package server

import (
	"fmt"

	"github.com/legrch/netgex/server/internal/gateway"
	"github.com/legrch/netgex/splash"
)

// displaySplash prints the splash screen, unless it is disabled
func (s *Server) displaySplash() {
	if !s.cfg.SplashDisabled {
		s.splashScreen().Display()
	}
}

// splashScreen describes the server as configured
func (s *Server) splashScreen() *splash.Splash {
	splashOpts := []splash.SplashOption{
		splash.WithGRPCAddress(s.cfg.GRPCAddress),
		splash.WithHTTPAddress(s.cfg.HTTPAddress),
		splash.WithMetricsAddress(s.cfg.MetricsAddress),
	}
	if s.cfg.PprofEnabled {
		splashOpts = append(splashOpts, splash.WithPprofAddress(s.cfg.PprofAddress))
	}

	// Add features
	if s.cfg.ReflectionEnabled {
		splashOpts = append(splashOpts, splash.WithFeature("gRPC Reflection"))
	}
	if s.cfg.HealthCheckEnabled {
		splashOpts = append(splashOpts, splash.WithFeature("Health Checks"))
	}
	if s.gwCORSEnabled {
		splashOpts = append(splashOpts, splash.WithFeature("CORS"))
	}

	// Without a document the Swagger UI is missing or empty
	if file, _ := gateway.SwaggerFile(s.cfg.SwaggerDir); s.cfg.SwaggerEnabled && file != "" {
		splashOpts = append(splashOpts, splash.WithSwaggerBasePath(s.cfg.SwaggerBasePath))
	}

	// Add telemetry features if enabled
	if s.telemetryEnabled {
		if s.cfg.Telemetry.OTEL.Enabled {
			splashOpts = append(splashOpts, splash.WithFeature(
				"OpenTelemetry",
			))
			if s.cfg.Telemetry.OTEL.TracesEnabled {
				splashOpts = append(splashOpts, splash.WithFeature(
					"  ↳ Traces",
				))
			}
			if s.cfg.Telemetry.OTEL.MetricsEnabled {
				splashOpts = append(splashOpts, splash.WithFeature(
					"  ↳ Metrics",
				))
			}
			if s.cfg.Telemetry.OTEL.LogsEnabled {
				splashOpts = append(splashOpts, splash.WithFeature(
					"  ↳ Logs",
				))
			}
		} else {
			// Only show individual backend information if OTEL is not enabled
			if s.cfg.Telemetry.Tracing.Enabled {
				splashOpts = append(splashOpts, splash.WithFeature(
					fmt.Sprintf("Tracing (%s)", s.cfg.Telemetry.Tracing.Backend),
				))
			}

			if s.cfg.Telemetry.Metrics.Enabled {
				splashOpts = append(splashOpts, splash.WithFeature(
					fmt.Sprintf("Metrics (%s)", s.cfg.Telemetry.Metrics.Backend),
				))
			}
		}

		if s.cfg.Telemetry.Profiling.Enabled {
			splashOpts = append(splashOpts, splash.WithFeature(
				fmt.Sprintf("Profiling (%s)", s.cfg.Telemetry.Profiling.Backend),
			))
		}
	}

	return splash.NewSplash(splashOpts...)
}
