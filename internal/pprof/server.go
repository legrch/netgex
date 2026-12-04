package pprof

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"net/http/pprof"
	"time"
)

// Server represents a server for exposing pprof profiling endpoints
type Server struct {
	logger *slog.Logger
	server *http.Server
}

// NewServer creates a new pprof server. It serves the pprof handlers and
// nothing else: not http.DefaultServeMux, where an application may have
// registered routes that must not appear on a diagnostic port.
func NewServer(logger *slog.Logger, address string) *Server {
	return &Server{
		logger: logger,
		server: &http.Server{
			Addr:              address,
			Handler:           handler(),
			ReadHeaderTimeout: 5 * time.Second, // Prevent Slowloris attacks
		},
	}
}

// handler routes what net/http/pprof serves on the default mux: the index, which
// also serves the named profiles such as heap and goroutine, and the four
// handlers with a route of their own. Like there, only GET is routed, which the
// mux also answers for HEAD, and any other method gets 405.
func handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /debug/pprof/", pprof.Index)
	mux.HandleFunc("GET /debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("GET /debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("GET /debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("GET /debug/pprof/trace", pprof.Trace)
	return mux
}

// PreRun prepares the pprof server
func (*Server) PreRun(_ context.Context) error {
	return nil
}

// Run starts the pprof server
func (p *Server) Run(_ context.Context) error {
	p.logger.Info("starting pprof server", "address", p.server.Addr)
	if err := p.server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return fmt.Errorf("pprof server error: %w", err)
	}
	return nil
}

// Shutdown gracefully stops the pprof server
func (p *Server) Shutdown(ctx context.Context) error {
	p.logger.Info("shutting down pprof server")
	if err := p.server.Shutdown(ctx); err != nil {
		// A running CPU profile or trace outlives any deadline; close it.
		return fmt.Errorf("pprof server shutdown error: %w", errors.Join(err, p.server.Close()))
	}
	return nil
}
