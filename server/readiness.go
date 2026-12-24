package server

import (
	"context"
	"errors"
	"fmt"

	"github.com/legrch/netgex/server/internal/readiness"
)

// ReadinessCheck is one thing the application needs to take traffic, such as its
// database.
type ReadinessCheck struct {
	// Name tells the check apart in the log. It must be unique.
	Name string
	// Check returns why the application is not ready, or nil. Its context ends after
	// two seconds, and carries nothing of the request. It must be safe to call from any
	// goroutine; it is never called twice at a time.
	Check func(ctx context.Context) error
}

// WithReadiness serves GET /readyz on the gateway: 200 {"status":"ready"} when every
// check passes, and 503 {"status":"unavailable"} otherwise and once the server begins to
// stop. The answer never says why; the log does. Checks of several calls add up, and
// without any the server is ready while it runs.
//
// Probes cost little: the checks run at the same time, in at most two seconds, once
// for all who ask at the moment, and the answer is given again for a second and a half.
// A check that panics or does not answer in time has failed.
//
// It is apart from GET /health, which says that the process is up and checks nothing,
// and from the gRPC health service: see WithHealthServer to set statuses there. Use
// /readyz to route traffic, and not to restart the process, which does not bring a
// database back.
func WithReadiness(checks ...ReadinessCheck) Option {
	return func(s *Server) {
		s.readinessEnabled = true
		s.readinessChecks = append(s.readinessChecks, checks...)
	}
}

// newReadiness returns the readiness of one run, nil without WithReadiness.
func (s *Server) newReadiness() *readiness.Readiness {
	if !s.readinessEnabled {
		return nil
	}
	checks := make([]readiness.Check, 0, len(s.readinessChecks))
	for _, check := range s.readinessChecks {
		checks = append(checks, readiness.Check{Name: check.Name, Run: check.Check})
	}
	return readiness.New(s.logger, checks...)
}

func validateReadiness(checks []ReadinessCheck) error {
	seen := make(map[string]struct{}, len(checks))
	for _, check := range checks {
		if check.Name == "" {
			return errors.New("a readiness check has no name")
		}
		if check.Check == nil {
			return fmt.Errorf("readiness check %q has no function", check.Name)
		}
		if _, twice := seen[check.Name]; twice {
			return fmt.Errorf("readiness check %q is given twice", check.Name)
		}
		seen[check.Name] = struct{}{}
	}
	return nil
}
