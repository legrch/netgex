package telemetry

import "github.com/legrch/netgex/internal/safelog"

// setupLogging adds the attributes of the service to the logger of the server and,
// with the global backend, prepares it to become the default one. The level, the
// format and the output are those of that logger.
func (s *Service) setupLogging() {
	cfg := s.config.Telemetry.Logging
	if !cfg.Enabled {
		s.logger.Info("structured logging is disabled")
		return
	}
	s.logger = s.logger.With(
		"service", s.config.ServiceName,
		"version", s.config.ServiceVersion,
		"environment", s.config.Environment,
	)
	if cfg.Backend == backendGlobal {
		s.defaultLogger = safelog.Inner(s.logger)
	}
}
