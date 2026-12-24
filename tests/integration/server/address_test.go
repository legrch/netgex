package server_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"testing"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/legrch/netgex/clientaddr"
	"github.com/legrch/netgex/internal/testkit"
	"github.com/legrch/netgex/internal/testkit/testapi"
	"github.com/legrch/netgex/internal/testkit/testapi/fake"
	"github.com/legrch/netgex/server"
)

// whoami answers with the key of the caller, and fails when it can see the secret.
type whoami struct{ fake.Account }

func (w *whoami) RegisterGRPC(s *grpc.Server) { testapi.RegisterAccountServer(s, w) }

func (*whoami) RegisterHTTP(ctx context.Context, mux *runtime.ServeMux, endpoint string, opts []grpc.DialOption) error {
	return testapi.RegisterAccountHandlerFromEndpoint(ctx, mux, endpoint, opts)
}

func newWhoami() *whoami {
	w := &whoami{}
	w.OnShow = func(ctx context.Context) (*testapi.AccountResponse, error) {
		md, _ := metadata.FromIncomingContext(ctx)
		plan := ""
		if len(md.Get("netgex-client-address")) > 0 {
			plan = "leaked"
		}
		return &testapi.AccountResponse{Name: clientaddr.Key(ctx), Plan: plan}, nil
	}
	return w
}

// addressLog notes the key of the caller that a log handler sees.
type addressLog struct {
	slog.Handler
	keys chan string
}

func (h addressLog) Handle(ctx context.Context, r slog.Record) error { //nolint:gocritic // the signature of slog
	if r.Message == "rpc" {
		h.keys <- clientaddr.Key(ctx)
	}
	return nil
}
func (h addressLog) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h addressLog) WithGroup(string) slog.Handler      { return h }

func TestServer_ClientAddress(t *testing.T) {
	keys := make(chan string, 1)
	logger := slog.New(addressLog{slog.NewTextHandler(io.Discard, nil), keys})
	r := start(t, server.WithLogger(logger), server.WithRequestLogging(true),
		server.WithServices(newWhoami()), server.WithClientAddress(clientaddr.Forwarded(1)))

	for name, tt := range map[string]struct{ header, value, want string }{
		"behind the proxy": {"X-Forwarded-For", "198.51.100.1, 2001:db8:1:2::9", "2001:db8:1:2::/64"},
		"past the proxy":   {"Accept", "*/*", clientaddr.Unknown}, // and not the address of the gateway
		"a forged value":   {"Grpc-Metadata-Netgex-Client-Address", "guess 198.51.100.1", clientaddr.Unknown},
	} {
		t.Run(name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, r.httpURL+"/v1/account", http.NoBody)
			require.NoError(t, err)
			req.Header.Set(tt.header, tt.value)
			resp, err := noKeepAlive.Do(req)
			require.NoError(t, err)
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
			assert.JSONEq(t, `{"name":"`+tt.want+`","plan":""}`, string(body))
			assert.Equal(t, tt.want, testkit.Receive(t, keys))
		})
	}

	// Directly over gRPC the client is the other end, whatever it says
	ctx := metadata.AppendToOutgoingContext(t.Context(), "netgex-client-address", "guess 198.51.100.1", "x-forwarded-for", "198.51.100.1")
	got, err := testapi.NewAccountClient(dial(t, r.grpcAddress)).Show(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1", got.GetName())
	assert.Empty(t, got.GetPlan(), "the secret is not for the method")
	assert.Equal(t, "127.0.0.1", testkit.Receive(t, keys))
	require.NoError(t, r.stop(t))
}

// The panic handler is called by the outermost recovery when a chained server option
// panics, and it knows the caller all the same.
func TestServer_ClientAddressForThePanicHandler(t *testing.T) {
	keys := make(chan string, 1)
	r := start(t, server.WithServices(newWhoami()), server.WithClientAddress(clientaddr.Forwarded(0)),
		server.WithGRPCServerOptions(grpc.ChainUnaryInterceptor(
			func(context.Context, any, *grpc.UnaryServerInfo, grpc.UnaryHandler) (any, error) { panic("boom") })),
		server.WithPanicHandler(func(ctx context.Context, _ string, _ any) { keys <- clientaddr.Key(ctx) }))
	resp, err := noKeepAlive.Get(r.httpURL + "/v1/account") //nolint:noctx // bounded by the client timeout
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.Equal(t, "127.0.0.1", testkit.Receive(t, keys))
	require.NoError(t, r.stop(t))
}
