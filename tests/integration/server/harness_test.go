package server_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/legrch/netgex/config"
	"github.com/legrch/netgex/internal/testkit"
	"github.com/legrch/netgex/server"
)

const deadlineUnaryMethod = "/netgex.test.Deadlines/Unary"

type deadlineService struct {
	handle func(context.Context) error
}

func (s deadlineService) RegisterGRPC(server *grpc.Server) {
	server.RegisterService(&grpc.ServiceDesc{
		ServiceName: "netgex.test.Deadlines",
		HandlerType: (*any)(nil),
		Methods: []grpc.MethodDesc{{
			MethodName: "Unary",
			Handler: func(_ any, ctx context.Context, dec func(any) error, chain grpc.UnaryServerInterceptor) (any, error) {
				in := new(emptypb.Empty)
				if err := dec(in); err != nil {
					return nil, err
				}
				handler := func(ctx context.Context, _ any) (any, error) {
					return new(emptypb.Empty), s.handle(ctx)
				}
				if chain == nil {
					return handler(ctx, in)
				}
				return chain(ctx, in, &grpc.UnaryServerInfo{FullMethod: deadlineUnaryMethod}, handler)
			},
		}},
	}, s)
}

func (deadlineService) RegisterHTTP(context.Context, *runtime.ServeMux, string, []grpc.DialOption) error {
	return nil
}

func invokeDeadlineUnary(t *testing.T, conn *grpc.ClientConn, ctx context.Context) error {
	t.Helper()
	return conn.Invoke(ctx, deadlineUnaryMethod, new(emptypb.Empty), new(emptypb.Empty))
}

func deadlineTestCallContext(t *testing.T) context.Context {
	t.Helper()
	// The watchdog cancels rather than times out, so its expiry reads as Canceled and
	// can never pass for the server's own DeadlineExceeded.
	ctx, cancel := context.WithCancel(context.Background())
	timer := time.AfterFunc(5*time.Second, cancel)
	t.Cleanup(func() { timer.Stop(); cancel() })
	return ctx
}

// running is a real server on loopback ports, started for one test.
type running struct {
	httpURL     string
	metricsURL  string
	grpcAddress string
	cancel      context.CancelFunc
	done        chan error
}

// noKeepAlive opens a connection per request, so no idle connection of the test
// client holds up a shutdown.
var noKeepAlive = &http.Client{
	Timeout:   5 * time.Second,
	Transport: &http.Transport{DisableKeepAlives: true},
}

// start runs a server and returns once its gRPC, HTTP and metrics listeners
// accept. Options given by the test are applied after the harness defaults.
func start(t *testing.T, opts ...server.Option) *running {
	t.Helper()
	return startWith(t, config.NewConfig(), opts...)
}

// startWith is start from a configuration, for what has no option.
func startWith(t *testing.T, cfg *config.Config, opts ...server.Option) *running {
	t.Helper()

	r := &running{grpcAddress: testkit.FreeAddress(t), done: make(chan error, 1)}
	httpAddress, metricsAddress := testkit.FreeAddress(t), testkit.FreeAddress(t)
	r.httpURL = "http://" + httpAddress
	r.metricsURL = "http://" + metricsAddress

	base := []server.Option{
		server.WithConfig(cfg),
		server.WithLogger(testkit.QuietLogger()),
		server.WithGRPCAddress(r.grpcAddress),
		server.WithHTTPAddress(httpAddress),
		server.WithMetricsAddress(metricsAddress),
		server.WithPprofAddress(testkit.FreeAddress(t)),
		server.WithCloseTimeout(2 * time.Second),
	}
	srv := server.NewServer(append(base, opts...)...)

	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	go func() { r.done <- srv.Run(ctx) }()
	t.Cleanup(cancel)

	// The listeners are bound in PreRun, before anything serves: a dial that succeeds
	// proves nothing. Wait for the HTTP servers to answer. The gateway registers its
	// handlers only once the gRPC server has begun to serve, so it answering says
	// that one does as well, without a call that the tests would then count.
	for _, url := range []string{r.httpURL + "/health", r.metricsURL + "/metrics"} {
		require.Eventually(t, func() bool {
			resp, err := noKeepAlive.Get(url) //nolint:noctx // bounded by the client timeout
			if err != nil {
				return false
			}
			return resp.Body.Close() == nil
		}, 5*time.Second, 20*time.Millisecond, "%s did not answer", url)
	}
	return r
}

// stop cancels the server and returns what Run returned.
func (r *running) stop(t *testing.T) error {
	t.Helper()
	r.cancel()
	select {
	case err := <-r.done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("server did not stop")
		return nil
	}
}
