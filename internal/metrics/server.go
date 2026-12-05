package metrics

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/legrch/netgex/internal/errjoin"
	"github.com/legrch/netgex/internal/safelog"
)

// Server represents a server for exposing Prometheus metrics
type Server struct {
	logger       *slog.Logger
	server       *http.Server
	closeTimeout time.Duration
	handler      http.Handler
	mux          *http.ServeMux
	// listener is bound in PreRun, so that an address that is taken fails the
	// start before anything is published or started
	listener net.Listener
}

// DefaultPath is where metrics are always served.
const DefaultPath = "/metrics"

// NewServer creates a new metrics server. It serves the process-wide default
// registry, where applications register their own collectors, together with any
// extra gatherers, which belong to one server.
func NewServer(logger *slog.Logger, address string, closeTimeout time.Duration, extra ...prometheus.Gatherer) *Server {
	mux := http.NewServeMux()
	handler := newHandler(logger, extra)
	mux.Handle(DefaultPath, handler)

	return &Server{
		logger: logger,
		server: &http.Server{
			Addr:              address,
			Handler:           mux,
			ReadHeaderTimeout: 5 * time.Second,
		},
		closeTimeout: closeTimeout,
		handler:      handler,
		mux:          mux,
	}
}

// Mount serves the same metrics on an additional path. A path the server cannot
// route next to DefaultPath is logged and ignored.
func (m *Server) Mount(path string) {
	if path == "" || path == DefaultPath {
		return
	}
	// ServeMux panics on an invalid or conflicting pattern
	defer func() {
		if p := recover(); p != nil {
			m.logger.Warn("ignoring the metrics path", "path", path, "reason", fmt.Sprint(p))
		}
	}()
	m.mux.Handle(path, m.handler)
}

func newHandler(logger *slog.Logger, extra []prometheus.Gatherer) http.Handler {
	gatherers := append(prometheus.Gatherers{prometheus.DefaultGatherer}, extra...)

	// A collector that clashes between two registries must not take the whole
	// scrape down: serve what gathered cleanly and log the rest.
	handler := promhttp.HandlerFor(gatherers, promhttp.HandlerOpts{
		ErrorHandling: promhttp.ContinueOnError,
		ErrorLog:      errorLog{logger},
	})

	// Keeps the promhttp_metric_handler_* series; safe to call once per server.
	return promhttp.InstrumentMetricHandler(prometheus.DefaultRegisterer, handler)
}

// errorLog adapts slog to promhttp.Logger.
type errorLog struct{ logger *slog.Logger }

func (l errorLog) Println(v ...any) {
	l.logger.Error("metrics gathering error", "error", strings.TrimSpace(fmt.Sprintln(v...)))
}

// PreRun binds the address of the metrics server
func (m *Server) PreRun(_ context.Context) error {
	lis, err := net.Listen("tcp", m.server.Addr)
	if err != nil {
		return fmt.Errorf("metrics server error: %w", err)
	}
	m.listener = lis
	return nil
}

// Run starts the metrics server
func (m *Server) Run(_ context.Context) error {
	safelog.Call(func() { m.logger.Info("starting metrics server", "address", m.server.Addr) })
	if err := m.serve(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("metrics server error: %w", err)
	}
	return nil
}

// Shutdown gracefully stops the metrics server
func (m *Server) Shutdown(ctx context.Context) error {
	// A server that never began to serve does not know of the listener
	defer m.closeListener()

	shutdownCtx, cancel := context.WithTimeout(ctx, m.closeTimeout)
	defer cancel()

	// Stopped first, logged after: see safelog.Call
	err := m.server.Shutdown(shutdownCtx)
	if err != nil {
		err = fmt.Errorf("metrics server shutdown error: %w", errjoin.Join(err, m.server.Close()))
	}
	m.closeListener() // before anything is logged
	safelog.Stopped(m.logger, "metrics server", err)
	return err
}

// serve serves the address bound in PreRun, or binds it, for a Run that no
// PreRun came before.
func (m *Server) serve() error {
	if m.listener == nil {
		return m.server.ListenAndServe()
	}
	return m.server.Serve(m.listener)
}

// closeListener releases the address; closing it again after the server has
// done so is harmless.
func (m *Server) closeListener() {
	if m.listener != nil {
		_ = m.listener.Close()
	}
}
