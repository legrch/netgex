package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/rs/cors"
	httpSwagger "github.com/swaggo/http-swagger/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/legrch/netgex/internal/safe"
	"github.com/legrch/netgex/server/internal/errjoin"
	"github.com/legrch/netgex/service"
)

// HeaderMatcherFunc is a function for matching headers in gRPC gateway
type HeaderMatcherFunc = func(string) (string, bool)

// WithTimeouts sets the HTTP transport budgets on the gateway's own server.
//
// ReadTimeout is the one that closes the slow-body hole: ReadHeaderTimeout
// bounds the headers, and a client that sends its headers promptly and then
// dribbles a body for seven minutes is inside no budget at all without this.
// A zero value leaves that dimension unlimited, matching net/http.
func WithTimeouts(read, readHeader, write, idle time.Duration) Option {
	return func(s *Server) {
		s.server.ReadTimeout = read
		s.server.ReadHeaderTimeout = readHeader
		s.server.WriteTimeout = write
		s.server.IdleTimeout = idle
	}
}

// Option is a function that configures a Server
type Option func(*Server)

// Server represents a gRPC-Gateway server
type Server struct {
	logger                *slog.Logger
	server                *http.Server
	closeTimeout          time.Duration
	grpcAddress           string
	httpAddress           string
	registrars            []service.Registrar
	muxOptions            []runtime.ServeMuxOption
	incomingHeaderMatcher HeaderMatcherFunc
	outgoingHeaderMatcher HeaderMatcherFunc
	middleware            []func(http.Handler) http.Handler
	corsEnabled           bool
	corsOptions           cors.Options
	pprofEnabled          bool
	swaggerEnabled        bool
	swaggerDir            string
	swaggerBasePath       string
	jsonConfig            *JSONConfig
	// readiness, when set, answers GET /readyz
	readiness http.Handler
	// drained is done once the HTTP drain is over. The backend gRPC connections
	// end with it, not with the Run context, which is canceled when shutdown
	// begins and would cut the requests still in flight.
	drained     context.Context
	markDrained context.CancelFunc
	// serving, when set, is closed once the gRPC server serves: Run registers the
	// handlers after that
	serving <-chan struct{}
	// registered is closed once the services are registered
	registered     chan struct{}
	registeredOnce sync.Once
	// listener is bound in PreRun, so that an address that is taken fails the
	// start before anything is published or started
	listener net.Listener
}

// HTTPServer exposes the listener this gateway will serve with, so a caller can
// ASK what budget it ended up with instead of trusting that an option arrived.
// Read-only by intent: the pointer is the live server, and callers configure it
// through options.
func (s *Server) HTTPServer() *http.Server { return s.server }

// NewServer creates a new gRPC-Gateway server
func NewServer(
	logger *slog.Logger,
	closeTimeout time.Duration,
	grpcAddress string,
	httpAddress string,
	opts ...Option,
) *Server {
	s := &Server{
		logger:       logger,
		closeTimeout: closeTimeout,
		grpcAddress:  grpcAddress,
		httpAddress:  httpAddress,
		server: &http.Server{
			Addr: httpAddress,
			// Headers only. This bounds the classic slow-HEADER Slowloris and
			// nothing else; a slow BODY walks straight past it. WithHTTPTimeouts
			// replaces all four together, which is why they are not four options.
			ReadHeaderTimeout: 5 * time.Second,
		},
		jsonConfig: DefaultJSONConfig(),
		registered: make(chan struct{}),
	}
	s.drained, s.markDrained = context.WithCancel(context.Background())

	// Apply options
	for _, opt := range opts {
		opt(s)
	}

	return s
}

// WithServing sets the signal that the gRPC server the gateway talks to is
// serving, which is when the services are registered on the gateway: a registrar
// may call that server, and a call made before it serves waits for a handshake
// that does not begin until then. Without it the gateway registers at once.
func WithServing(serving <-chan struct{}) Option {
	return func(s *Server) {
		s.serving = serving
	}
}

// WithReadiness sets what answers GET /readyz.
func WithReadiness(handler http.Handler) Option {
	return func(s *Server) {
		s.readiness = handler
	}
}

// WithServices sets the service registrars for the gateway
func WithServices(registrars ...service.Registrar) Option {
	return func(s *Server) {
		s.registrars = append(s.registrars, registrars...)
	}
}

// WithMuxOptions sets the gRPC-Gateway mux options
func WithMuxOptions(options ...runtime.ServeMuxOption) Option {
	return func(s *Server) {
		s.muxOptions = append(s.muxOptions, options...)
	}
}

// WithIncomingHeaderMatcher sets the incoming header matcher function
func WithIncomingHeaderMatcher(matcher HeaderMatcherFunc) Option {
	return func(s *Server) {
		s.incomingHeaderMatcher = matcher
	}
}

// WithOutgoingHeaderMatcher sets the outgoing header matcher function
func WithOutgoingHeaderMatcher(matcher HeaderMatcherFunc) Option {
	return func(s *Server) {
		s.outgoingHeaderMatcher = matcher
	}
}

// WithMiddleware adds what goes around every handler of the server, the first outermost.
// CORS is around it, so that a page can read an answer the middleware gives itself.
func WithMiddleware(middleware ...func(http.Handler) http.Handler) Option {
	return func(s *Server) {
		s.middleware = append(s.middleware, middleware...)
	}
}

// WithCORS enables CORS support
func WithCORS(options *cors.Options) Option {
	return func(s *Server) {
		s.corsEnabled = true
		s.corsOptions = *options
	}
}

// WithPprof enables the pprof profiler
func WithPprof(enabled bool) Option {
	return func(s *Server) {
		s.pprofEnabled = enabled
	}
}

// WithSwagger enables Swagger UI
func WithSwagger(dir, basePath string) Option {
	return func(s *Server) {
		s.swaggerEnabled = true
		s.swaggerDir = dir
		s.swaggerBasePath = basePath
	}
}

// WithJSONConfig sets the JSON configuration for the gateway
func WithJSONConfig(config *JSONConfig) Option {
	return func(s *Server) {
		s.jsonConfig = config
	}
}

// PreRun binds the address of the gateway server. The services are registered on
// it in Run, once the gRPC server is up: a registrar may talk to that server, to
// dial it and wait for its readiness for one, which it cannot while the server has
// not begun to serve.
func (s *Server) PreRun(_ context.Context) error {
	lis, err := net.Listen("tcp", s.server.Addr)
	if err != nil {
		return fmt.Errorf("gateway server error: %w", err)
	}
	s.listener = lis

	return nil
}

// Registered returns a channel that is closed once the services are registered on
// the gateway, which Run does before it serves. It is never closed when the
// registration fails: Run returns the error.
func (s *Server) Registered() <-chan struct{} { return s.registered }

// outgoingTrailer passes the trailers of a call on under the default name, except
// the details of an error. gRPC puts them in a binary trailer, which the gateway
// writes as it is, and those bytes break the response of a client that asked for
// trailers. The body of the response carries the details already.
func outgoingTrailer(key string) (string, bool) {
	return runtime.MetadataTrailerPrefix + key, !strings.EqualFold(key, "grpc-status-details-bin")
}

// removeUploads removes the files of a multipart form that a handler has parsed. net/http
// does so for its own request only, and the mux gives a handler a copy.
func removeUploads(next runtime.HandlerFunc) runtime.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request, pathParams map[string]string) {
		defer func() {
			if r.MultipartForm != nil {
				_ = r.MultipartForm.RemoveAll()
			}
		}()
		next(w, r, pathParams)
	}
}

// prepare creates the handler of the server and registers the services on it.
func (s *Server) prepare(ctx context.Context) error {
	s.logger.Info("registering the gateway handlers", "grpc_address", s.grpcAddress)

	// Create JSON marshaling options
	jsonOpts := runtime.WithMarshalerOption(runtime.MIMEWildcard, &runtime.JSONPb{
		MarshalOptions: protojson.MarshalOptions{
			UseProtoNames:   s.jsonConfig.UseProtoNames,
			EmitUnpopulated: s.jsonConfig.EmitUnpopulated,
			UseEnumNumbers:  s.jsonConfig.UseEnumNumbers,
			AllowPartial:    s.jsonConfig.AllowPartial,
			Multiline:       s.jsonConfig.Multiline,
			Indent:          s.jsonConfig.Indent,
		},
	})

	// The application's options come last, so that they win
	muxOptions := append([]runtime.ServeMuxOption{jsonOpts, runtime.WithOutgoingTrailerMatcher(outgoingTrailer)}, s.muxOptions...)
	// Next to the handlers, whose request the middlewares of the application may have copied
	muxOptions = append(muxOptions, runtime.WithMiddlewares(removeUploads))

	// Create gRPC-Gateway mux
	gwmux := runtime.NewServeMux(muxOptions...)

	// Set up gRPC connection options
	opts := []grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		// The server is in this process: HTTPS_PROXY is not for it, and it bounds its
		// own messages
		grpc.WithNoProxy(),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(math.MaxInt32)),
	}

	// Generated handlers close their backend connection when this context is
	// done, so it keeps the values of ctx and ends only after the drain.
	backendCtx, closeBackends := context.WithCancel(context.WithoutCancel(ctx))
	context.AfterFunc(s.drained, closeBackends)

	// While the handlers are being registered, ctx still cancels the work
	detach := context.AfterFunc(ctx, closeBackends)

	// Register all service handlers
	for _, registrar := range s.registrars {
		if err := registrar.RegisterHTTP(backendCtx, gwmux, s.grpcAddress, opts); err != nil {
			detach()
			closeBackends()
			return errjoin.Wrap("failed to register gateway", err)
		}
	}
	detach()

	// Create root HTTP mux
	mux := http.NewServeMux()
	mux.Handle("/", gwmux)

	// Add health check endpoints
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("OK"))
	})

	if s.readiness != nil {
		mux.Handle("GET /readyz", s.readiness)
	}

	// Add Swagger UI if configured
	if s.swaggerEnabled {
		s.registerSwaggerHandler(mux)
	}

	var handler http.Handler = mux
	for _, wrap := range slices.Backward(s.middleware) {
		handler = wrap(handler)
	}

	// Apply CORS if enabled
	if s.corsEnabled {
		handler = cors.New(s.corsOptions).Handler(handler)
	}

	// Set the handler
	s.server.Handler = handler
	s.registeredOnce.Do(func() { close(s.registered) })

	return nil
}

// Run starts the gRPC-Gateway server
func (s *Server) Run(ctx context.Context) error {
	// The gRPC server accepts connections once it serves: a registrar that calls
	// it, to wait for its readiness for one, would have to wait for the handshake
	// otherwise, and a call with a deadline of its own would fail.
	if s.serving != nil {
		select {
		case <-s.serving:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	if err := s.prepare(ctx); err != nil {
		// Not logged here: the server logs the error of a process, after the stop
		return err
	}

	// Start the HTTP server
	safe.Log(func() { s.logger.Info("starting gRPC-Gateway server", "address", s.server.Addr) })
	if err := s.serve(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("gateway server error: %w", err)
	}

	return nil
}

// Shutdown gracefully stops the gRPC-Gateway server
func (s *Server) Shutdown(ctx context.Context) error {
	shutdownCtx, cancel := context.WithTimeout(ctx, s.closeTimeout)
	defer cancel()

	defer s.markDrained()
	// A server that never began to serve does not know of the listener
	defer s.closeListener()

	// Stopped first, logged after: see safelog.Call
	err := s.server.Shutdown(shutdownCtx)
	if err != nil {
		// The drain ran out of time: cut the remaining connections rather
		// than leave them to outlive the server.
		err = fmt.Errorf("gateway server shutdown error: %w", errjoin.Join(err, s.server.Close()))
	}
	s.markDrained() // both before anything is logged
	s.closeListener()
	safe.LogStopped(s.logger, "gRPC-Gateway server", err)
	return err
}

// SwaggerFile returns the first *.swagger.json file of dir, which the Swagger UI shows, or
// "" when there is none.
func SwaggerFile(dir string) (string, error) {
	entries, err := os.ReadDir(dir)
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".swagger.json") {
			return filepath.Join(dir, entry.Name()), nil
		}
	}
	return "", err
}

// registerSwaggerHandler registers the Swagger UI handler
func (s *Server) registerSwaggerHandler(mux *http.ServeMux) {
	// Check if swagger directory exists
	if _, err := os.Stat(s.swaggerDir); os.IsNotExist(err) {
		s.logger.Warn("swagger directory does not exist", "dir", s.swaggerDir)
		return
	}

	swaggerFile, err := SwaggerFile(s.swaggerDir)
	if err != nil {
		s.logger.Warn("failed to read swagger directory", "error", err)
		return
	}
	if swaggerFile == "" {
		s.logger.Warn("no *.swagger.json file for the Swagger UI", "dir", s.swaggerDir)
	} else {
		mux.HandleFunc("/swagger/doc.json", func(w http.ResponseWriter, r *http.Request) {
			http.ServeFile(w, r, swaggerFile)
		})
	}

	// Configure swagger options
	swaggerOptions := []func(config *httpSwagger.Config){
		httpSwagger.URL("doc.json"),
	}

	// Add base path configuration if provided
	if s.swaggerBasePath != "" {
		swaggerOptions = append(swaggerOptions,
			httpSwagger.BeforeScript(`const UrlMutatorPlugin = (system) => ({
			  rootInjects: {
				setScheme: (scheme) => {
				  const jsonSpec = system.getState().toJSON().spec.json;
				  const schemes = Array.isArray(scheme) ? scheme : [scheme];
				  const newJsonSpec = Object.assign({}, jsonSpec, { schemes });
			
				  return system.specActions.updateJsonSpec(newJsonSpec);
				},
				setHost: (host) => {
				  const jsonSpec = system.getState().toJSON().spec.json;
				  const newJsonSpec = Object.assign({}, jsonSpec, { host });
			
				  return system.specActions.updateJsonSpec(newJsonSpec);
				},
				setBasePath: (basePath) => {
				  const jsonSpec = system.getState().toJSON().spec.json;
				  const newJsonSpec = Object.assign({}, jsonSpec, { basePath });
			
				  return system.specActions.updateJsonSpec(newJsonSpec);
				}
			  }
			});`),
			httpSwagger.Plugins([]string{"UrlMutatorPlugin"}),
			httpSwagger.UIConfig(map[string]string{
				"onComplete": fmt.Sprintf(`() => { window.ui.setBasePath('%s') }`, s.swaggerBasePath),
			}),
		)
	}

	// Register swagger handler
	mux.Handle("/swagger/", httpSwagger.Handler(swaggerOptions...))
	s.logger.Info("swagger UI enabled", "basePath", s.swaggerBasePath)
}

// serve serves the address bound in PreRun, or binds it, for a Run that no
// PreRun came before.
func (s *Server) serve() error {
	if s.listener == nil {
		return s.server.ListenAndServe()
	}
	return s.server.Serve(s.listener)
}

// closeListener releases the address; closing it again after the server has
// done so is harmless.
func (s *Server) closeListener() {
	if s.listener != nil {
		_ = s.listener.Close()
	}
}
