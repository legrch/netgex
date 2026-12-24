package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"

	"github.com/grafana/pyroscope-go"
)

// errProfilingEndpoint does not repeat the endpoint, which may have a password in it.
var errProfilingEndpoint = errors.New("the profiling endpoint must be a URL with http or https, such as http://localhost:4040")

// samplesPerUnit converts the configured sample rate to a sampling frequency
const samplesPerUnit = 100

// setupProfiling configures continuous profiling based on the provided configuration
func (s *Service) setupProfiling(_ context.Context) error {
	cfg := s.config.Telemetry.Profiling

	if !cfg.Enabled {
		s.logger.Info("continuous profiling is disabled")
		return nil
	}

	switch cfg.Backend {
	case "pyroscope", "phlare":
		endpoint, err := url.Parse(cfg.Endpoint)
		if err != nil || endpoint.Host == "" || !overHTTP(endpoint) {
			return errProfilingEndpoint
		}
		// The profiler logs the address, which must not have the password in it
		password, _ := endpoint.User.Password()
		user := endpoint.User.Username()
		endpoint.User = nil
		profileTypes := parseProfileTypes(cfg.Types)

		profiler, err := pyroscope.Start(pyroscope.Config{
			ApplicationName:   s.config.ServiceName,
			ServerAddress:     endpoint.String(),
			BasicAuthUser:     user,
			BasicAuthPassword: password,
			Logger:            newPyroscopeLogger(s.logger),
			ProfileTypes:      profileTypes,
			Tags: map[string]string{
				"version":     s.config.ServiceVersion,
				"environment": s.config.Environment,
			},
			SampleRate: uint32(cfg.SampleRate * samplesPerUnit), // Convert to sampling frequency
		})

		if err != nil {
			return fmt.Errorf("failed to start pyroscope profiler: %w", err)
		}

		s.profiler = profiler
		s.logger.Info("pyroscope profiler initialized",
			"endpoint", endpoint.String(),
			"types", cfg.Types)

	case "pprof":
		// We're using the internal/pprof package which is already configured
		// in the server.Run() method, so we just log that we're using it
		s.logger.Info("using pprof profiler on address", "address", s.config.PprofAddress)
		return nil

	case backendOTLP:
		s.logger.Info("OTLP profiling is not fully supported yet")
		// Future: implement OTLP profiles when standard is more mature
		return nil

	case backendNone:
		s.logger.Info("profiling is explicitly disabled")
		return nil

	default:
		return fmt.Errorf("unsupported profiling backend: %s", cfg.Backend)
	}

	s.logger.Info("continuous profiling initialized successfully", "backend", cfg.Backend)
	return nil
}

// newPyroscopeLogger creates a logger adapter for Pyroscope that uses slog
func newPyroscopeLogger(logger *slog.Logger) pyroscope.Logger {
	return &pyroscopeLoggerAdapter{logger: logger}
}

// pyroscopeLoggerAdapter adapts slog for use with Pyroscope
type pyroscopeLoggerAdapter struct {
	logger *slog.Logger
}

func (l *pyroscopeLoggerAdapter) Errorf(format string, args ...any) {
	l.logger.Error(fmt.Sprintf(format, args...))
}

func (l *pyroscopeLoggerAdapter) Infof(format string, args ...any) {
	l.logger.Info(fmt.Sprintf(format, args...))
}

func (l *pyroscopeLoggerAdapter) Debugf(format string, args ...any) {
	l.logger.Debug(fmt.Sprintf(format, args...))
}

// parseProfileTypes converts a comma-separated string of profile types to Pyroscope types
func parseProfileTypes(types string) []pyroscope.ProfileType {
	var profileTypes []pyroscope.ProfileType

	typeMap := map[string]pyroscope.ProfileType{
		"cpu":       pyroscope.ProfileCPU,
		"heap":      pyroscope.ProfileAllocObjects,
		"alloc":     pyroscope.ProfileAllocSpace,
		"goroutine": pyroscope.ProfileGoroutines,
		"mutex":     pyroscope.ProfileMutexCount,
		"block":     pyroscope.ProfileBlockCount,
	}

	for _, t := range strings.Split(types, ",") {
		if pt, ok := typeMap[strings.TrimSpace(t)]; ok {
			profileTypes = append(profileTypes, pt)
		}
	}

	// Default to CPU if no valid types
	if len(profileTypes) == 0 {
		profileTypes = append(profileTypes, pyroscope.ProfileCPU)
	}

	return profileTypes
}
