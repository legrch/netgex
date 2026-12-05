package pprof

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"

	"net/http/pprof"
	"time"

	"github.com/legrch/netgex/internal/errjoin"
	"github.com/legrch/netgex/internal/safelog"
)

// Server represents a server for exposing pprof profiling endpoints
type Server struct {
	logger *slog.Logger
	server *http.Server
	// listener is bound in PreRun, so that an address that is taken fails the
	// start before anything is published or started
	listener net.Listener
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
			// Without this, a server-wide OPTIONS * is answered by net/http itself, with
			// 200, before the handler that serves GET only is asked
			DisableGeneralOptionsHandler: true,
		},
	}
}

// handler routes what net/http/pprof serves on the default mux: the index, which
// also serves the named profiles such as heap and goroutine, and the four
// handlers with a route of their own. Only GET is served, and any other method
// gets 405, HEAD included: net/http/pprof would start a CPU profile or a trace
// for a HEAD request and discard what it recorded.
//
// The guard is around the whole mux, not around each handler: the mux answers
// with a redirect, before it reaches a handler, to a path that is not clean or
// that lacks its trailing slash, and a redirect is not what a method that is not
// served should get.
//
// The routes are plain patterns, with the method checked here, rather than
// "GET /path" patterns: GODEBUG=httpmuxgo121=1 turns the mux back into the one
// from before Go 1.22, which has no methods in patterns and would never match
// them.
func handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	return getOnly(mux)
}

// getOnly refuses every method but GET with 405.
func getOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// PreRun binds the address of the pprof server
func (p *Server) PreRun(_ context.Context) error {
	lis, err := net.Listen("tcp", p.server.Addr)
	if err != nil {
		return fmt.Errorf("pprof server error: %w", err)
	}
	p.listener = lis
	return nil
}

// Run starts the pprof server
func (p *Server) Run(_ context.Context) error {
	safelog.Call(func() { p.logger.Info("starting pprof server", "address", p.server.Addr) })
	if err := p.serve(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("pprof server error: %w", err)
	}
	return nil
}

// serve serves the address bound in PreRun, or binds it, for a Run that no
// PreRun came before.
func (p *Server) serve() error {
	if p.listener == nil {
		return p.server.ListenAndServe()
	}
	return p.server.Serve(p.listener)
}

// Shutdown gracefully stops the pprof server
func (p *Server) Shutdown(ctx context.Context) error {
	// A server that never began to serve does not know of the listener
	defer p.closeListener()

	// Stopped first, logged after: see safelog.Call
	err := p.server.Shutdown(ctx)
	if err != nil {
		// A running CPU profile or trace outlives any deadline; close it.
		err = fmt.Errorf("pprof server shutdown error: %w", errjoin.Join(err, p.server.Close()))
	}
	p.closeListener() // before anything is logged
	safelog.Stopped(p.logger, "pprof server", err)
	return err
}

// closeListener releases the address; closing it again after the server has
// done so is harmless.
func (p *Server) closeListener() {
	if p.listener != nil {
		_ = p.listener.Close()
	}
}
