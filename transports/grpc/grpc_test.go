package grpc_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/legrch/netgex/errx"
	"github.com/legrch/netgex/internal/testkit/testapi"
	"github.com/legrch/netgex/internal/testkit/testapi/fake"
	"github.com/legrch/netgex/internal/testkit/testapi/testapiconnect"
	rpcv1 "github.com/legrch/netgex/proto/netgex/rpc/v1"
	"github.com/legrch/netgex/server"
	bridge "github.com/legrch/netgex/transports/grpc"
)

const accountName = "netgex.testapi.v1.Account"

var notFound = errx.Define(errx.NotFound, "netgex.test", "no_account", "no such account")

// registrar registers the account the way it says.
type registrar func(*grpc.Server)

func (r registrar) RegisterGRPC(s *grpc.Server) { r(s) }

func (registrar) RegisterHTTP(ctx context.Context, mux *runtime.ServeMux, endpoint string, opts []grpc.DialOption) error {
	return testapi.RegisterAccountHandlerFromEndpoint(ctx, mux, endpoint, opts)
}

// direct is a service on grpc-go as generated, bridged the same one behind a chain.
func direct(account *fake.Account) registrar {
	return func(s *grpc.Server) { testapi.RegisterAccountServer(s, account) }
}

func bridged(t *testing.T, account *fake.Account, chain ...connect.ServerInterceptor) registrar {
	return func(s *grpc.Server) {
		srv := connect.NewServer(chain...)
		testapiconnect.RegisterAccountHandler(srv, account)
		if err := bridge.Register(s, srv, bridge.Service{Name: accountName, Implementation: account}); err != nil {
			t.Error(err)
		}
	}
}

type running struct {
	url    string
	client testapi.AccountClient
}

// free returns loopback addresses that were free a moment ago.
func free(t *testing.T, n int) []string {
	t.Helper()
	addresses, held := make([]string, n), make([]net.Listener, n)
	for i := range addresses {
		l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addresses[i], held[i] = l.Addr().String(), l
	}
	for _, l := range held { // one closed earlier could have been handed out again
		_ = l.Close()
	}
	return addresses
}

// start runs a whole server on loopback ports: gRPC and the gateway in front of it.
func start(t *testing.T, r registrar, opts ...server.Option) running {
	t.Helper()
	addresses := free(t, 4)
	srv := server.NewServer(append([]server.Option{
		server.WithLogger(slog.New(slog.DiscardHandler)), server.WithCloseTimeout(2 * time.Second),
		server.WithGRPCAddress(addresses[0]), server.WithHTTPAddress(addresses[1]),
		server.WithMetricsAddress(addresses[2]), server.WithPprofAddress(addresses[3]),
		server.WithErrorMapper(server.ErrorMapperConfig{}), server.WithServices(r),
	}, opts...)...)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	conn, err := grpc.NewClient("passthrough:///"+addresses[0], grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	url := "http://" + addresses[1]
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if a, err := get(t.Context(), url+"/health", ""); err == nil && a.Status == http.StatusOK {
			return running{url: url, client: testapi.NewAccountClient(conn)}
		}
		if time.Now().After(deadline) {
			t.Fatal("the server did not start")
		}
	}
}

// answer is all of a response that a client can see, but for the date.
type answer struct {
	Status          int
	Header, Trailer http.Header
	Body            string
}

func get(ctx context.Context, url, te string) (answer, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return answer{}, err
	}
	if te != "" {
		req.Header.Set("TE", te)
	}
	res, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
	if err != nil {
		return answer{}, err
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body) // to the end, where the trailers are
	res.Header.Del("Date")
	return answer{res.StatusCode, res.Header, res.Trailer, string(body)}, err
}

// headers lets the headers a browser knows through and prefixes no other.
func headers(key string) (string, bool) { return key, key != "content-type" }

// show answers with metadata set the gRPC way, in every form an application uses.
func show(result error) func(context.Context) (*testapi.AccountResponse, error) {
	return func(ctx context.Context) (*testapi.AccountResponse, error) {
		err := errors.Join(
			grpc.SetHeader(ctx, metadata.Pairs("cache-control", "no-store", "x-opaque", "a=b; c")),
			grpc.SetTrailer(ctx, metadata.Pairs("x-step", "1", "x-step", "2")),
		)
		if err != nil {
			return nil, err
		}
		if result != nil {
			return nil, result
		}
		return &testapi.AccountResponse{Name: "one"}, nil
	}
}

// A service behind the bridge answers byte for byte as the same service registered
// with grpc-go, over gRPC and through the gateway, with trailers asked for or not.
func TestSameAsDirect(t *testing.T) {
	private := errors.New("password=1")
	for name, tc := range map[string]struct {
		err    error
		status int
		code   codes.Code
		body   string // a part of it
	}{
		"success":      {nil, http.StatusOK, codes.OK, `"one"`},
		"classified":   {notFound.Cause(private), http.StatusNotFound, codes.NotFound, `"no_account"`},
		"unclassified": {private, http.StatusInternalServerError, codes.Internal, `internal error`},
		"own status":   {status.Error(codes.Aborted, "again"), http.StatusConflict, codes.Aborted, `again`},
	} {
		t.Run(name, func(t *testing.T) {
			account := &fake.Account{OnShow: show(tc.err)}
			mux := server.WithGatewayMuxOptions(runtime.WithOutgoingHeaderMatcher(headers))
			var logged [2][]error
			before := start(t, direct(account), mux, logErrors(&logged[0]))
			after := start(t, bridged(t, account), mux, logErrors(&logged[1]))

			plain := sameOverHTTP(t, before.url, after.url, "", nil)
			asked := sameOverHTTP(t, before.url, after.url, "trailers", http.Header{"Grpc-Trailer-X-Step": {"1", "2"}})
			if plain.Status != tc.status || !strings.Contains(plain.Body, tc.body) || strings.Contains(plain.Body, "password") {
				t.Errorf("HTTP: %d %s", plain.Status, plain.Body)
			}
			if asked.Status != plain.Status || asked.Body != plain.Body {
				t.Errorf("asking for trailers changed the answer: %+v, %+v", plain, asked)
			}
			st := sameOverGRPC(t, before.client, after.client)
			if st.Code() != tc.code || (len(st.Details()) > 0) != (name == "classified") {
				t.Errorf("gRPC: %v, details %v", st, st.Details())
			}
			if !reflect.DeepEqual(logged[0], logged[1]) {
				t.Errorf("logged %v, want %v", logged[1], logged[0])
			}
		})
	}
}

func sameOverHTTP(t *testing.T, direct, bridged, te string, trailer http.Header) answer {
	t.Helper()
	want, err := get(t.Context(), direct+"/v1/account", te)
	if err != nil {
		t.Fatalf("direct, TE %q: %v", te, err)
	}
	got, err := get(t.Context(), bridged+"/v1/account", te)
	if err != nil {
		t.Fatalf("bridged, TE %q: %v", te, err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("TE %q:\nbridged %+v\ndirect  %+v", te, got, want)
	}
	if got.Header.Get("Cache-Control") != "no-store" || got.Header.Get("X-Opaque") != "a=b; c" {
		t.Errorf("TE %q: headers %v", te, got.Header)
	}
	if !reflect.DeepEqual(got.Trailer, trailer) {
		t.Errorf("TE %q: trailers %v", te, got.Trailer)
	}
	return got
}

func sameOverGRPC(t *testing.T, direct, bridged testapi.AccountClient) *status.Status {
	t.Helper()
	var st *status.Status
	var seen [2]string
	for i, client := range []testapi.AccountClient{direct, bridged} {
		var header, trailer metadata.MD
		resp, err := client.Show(t.Context(), &emptypb.Empty{}, grpc.Header(&header), grpc.Trailer(&trailer))
		st = status.Convert(err)
		seen[i] = fmt.Sprint(resp.GetName(), st.Proto(), header, trailer)
	}
	if seen[0] != seen[1] {
		t.Errorf("gRPC:\nbridged %s\ndirect  %s", seen[1], seen[0])
	}
	return st
}

// logErrors records the original errors, which the application logs.
func logErrors(to *[]error) server.Option {
	var mu sync.Mutex
	return server.WithErrorMapper(server.ErrorMapperConfig{Log: func(_ context.Context, _ string, err error, _ []string) {
		mu.Lock()
		defer mu.Unlock()
		*to = append(*to, err)
	}})
}

func TestTheApplicationChoosesTheTrailers(t *testing.T) {
	account := &fake.Account{OnShow: show(notFound)}
	only := runtime.WithOutgoingTrailerMatcher(func(key string) (string, bool) { return "X-Mine", key == "x-step" })
	got, err := get(t.Context(), start(t, bridged(t, account), server.WithGatewayMuxOptions(only)).url+"/v1/account", "trailers")
	if err != nil || !reflect.DeepEqual(got.Trailer, http.Header{"X-Mine": {"1", "2"}}) {
		t.Errorf("trailers %v, %v", got.Trailer, err)
	}
}

func TestConnectHeaders(t *testing.T) {
	raw := "\x00\xff"
	account := &fake.Account{OnRename: func(ctx context.Context, req *testapi.RenameRequest) (*testapi.AccountResponse, error) {
		info, _ := connect.CallInfoForServerContext(ctx)
		if data, err := connect.DecodeBinaryHeader(info.RequestHeader().Get("token-bin")); err != nil || string(data) != raw {
			t.Errorf("binary header %q, %v", data, err)
		}
		if info.Protocol != "grpc" || info.PeerAddr == "" || info.RequestHeader().Get("tenant") != "one" {
			t.Errorf("call info %+v, tenant %q", info, info.RequestHeader().Get("tenant"))
		}
		info.ResponseHeader().Set("Cache-Control", "no-store")
		encoded := connect.EncodeBinaryHeader([]byte(raw))
		info.ResponseHeader().Set("joined-bin", encoded+", "+encoded+"=")
		info.ResponseHeader().Set("wrong-bin", "?")
		info.ResponseTrailer().Set("proof-bin", encoded)
		return &testapi.AccountResponse{Name: req.GetName()}, nil
	}}
	client := start(t, bridged(t, account)).client
	ctx := metadata.AppendToOutgoingContext(t.Context(), "tenant", "one", "token-bin", raw)
	var header, trailer metadata.MD
	resp, err := client.Rename(ctx, &testapi.RenameRequest{Name: "two"}, grpc.Header(&header), grpc.Trailer(&trailer))
	if err != nil || resp.GetName() != "two" {
		t.Fatalf("Rename() = %v, %v", resp, err)
	}
	got := [][]string{header["cache-control"], header["joined-bin"], header["wrong-bin"], trailer["proof-bin"]}
	if want := [][]string{{"no-store"}, {raw, raw}, {"?"}, {raw}}; !reflect.DeepEqual(got, want) {
		t.Errorf("response metadata %q, want %q", got, want)
	}
}

// Two calls stand in the method at once, and each gets its own metadata back.
func TestParallelCallsKeepTheirMetadata(t *testing.T) {
	var both sync.WaitGroup
	both.Add(2)
	account := &fake.Account{OnRename: func(ctx context.Context, req *testapi.RenameRequest) (*testapi.AccountResponse, error) {
		both.Done()
		both.Wait()
		info, _ := connect.CallInfoForServerContext(ctx)
		info.ResponseHeader().Set("x-connect", req.GetName())
		return &testapi.AccountResponse{Name: req.GetName()}, errors.Join(
			grpc.SetHeader(ctx, metadata.Pairs("x-grpc", req.GetName())), grpc.SetTrailer(ctx, metadata.Pairs("x-last", req.GetName())))
	}}
	client := start(t, bridged(t, account)).client
	var wg sync.WaitGroup
	for _, name := range []string{"one", "two"} {
		wg.Go(func() {
			var header, trailer metadata.MD
			resp, err := client.Rename(t.Context(), &testapi.RenameRequest{Name: name}, grpc.Header(&header), grpc.Trailer(&trailer))
			got := slices.Concat([]string{resp.GetName()}, header["x-connect"], header["x-grpc"], trailer["x-last"])
			if err != nil || !slices.Equal(got, []string{name, name, name, name}) {
				t.Errorf("%s got %s, %v", name, got, err)
			}
		})
	}
	wg.Wait()
}

func TestCancellationReachesTheMethod(t *testing.T) {
	entered, ended := make(chan struct{}), make(chan error, 1)
	account := &fake.Account{OnShow: func(ctx context.Context) (*testapi.AccountResponse, error) {
		entered <- struct{}{}
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
		ended <- ctx.Err()
		return nil, ctx.Err()
	}}
	r := start(t, bridged(t, account))
	for name, call := range map[string]func(context.Context) error{
		"gRPC": func(ctx context.Context) error { _, err := r.client.Show(ctx, &emptypb.Empty{}); return err },
		"HTTP": func(ctx context.Context) error { _, err := get(ctx, r.url+"/v1/account", ""); return err },
	} {
		ctx, cancel := context.WithCancel(t.Context())
		result := make(chan error, 1)
		go func() { result <- call(ctx) }()
		<-entered
		cancel()
		if err := <-ended; !errors.Is(err, context.Canceled) {
			t.Errorf("%s: the method saw %v", name, err)
		}
		if err := <-result; err == nil {
			t.Errorf("%s: a canceled call succeeded", name)
		}
	}
}

// Every policy runs once for a call, on whichever side it is installed, and a
// refusal keeps the method from running.
func TestPoliciesRunOnce(t *testing.T) {
	var inner, outer atomic.Int64
	refused := errx.New(errx.Forbidden, "access denied")
	account := &fake.Account{}
	r := start(t, bridged(t, account, func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			inner.Add(1)
			info, _ := connect.CallInfoForServerContext(ctx)
			if info.RequestHeader().Get("authorization") == "" {
				return refused
			}
			return next(ctx, spec, stream)
		}
	}), server.WithGRPCUnaryInterceptors(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		if _, typed := req.(*emptypb.Empty); typed && info.FullMethod == "/"+accountName+"/Show" {
			outer.Add(1)
		}
		return next(ctx, req)
	}))
	if _, err := r.client.Show(t.Context(), &emptypb.Empty{}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("gRPC: %v", err)
	}
	if got, err := get(t.Context(), r.url+"/v1/account", "trailers"); err != nil || got.Status != http.StatusForbidden {
		t.Errorf("HTTP: %+v, %v", got, err)
	}
	if account.Calls.Load() != 0 || inner.Load() != 2 || outer.Load() != 2 {
		t.Errorf("method %d, chain %d, gRPC interceptor %d", account.Calls.Load(), inner.Load(), outer.Load())
	}
	ctx := metadata.AppendToOutgoingContext(t.Context(), "authorization", "Bearer x")
	if _, err := r.client.Show(ctx, &emptypb.Empty{}); err != nil || account.Calls.Load() != 1 || inner.Load() != 3 || outer.Load() != 3 {
		t.Errorf("%v: method %d, chain %d, gRPC interceptor %d", err, account.Calls.Load(), inner.Load(), outer.Load())
	}
}

// The bridge serves the methods a direct registration does, no more and no fewer.
func TestSameMethodsAsDirect(t *testing.T) {
	account := &fake.Account{}
	var served [2]map[string]grpc.ServiceInfo
	for i, r := range []registrar{direct(account), bridged(t, account)} {
		s := grpc.NewServer()
		r.RegisterGRPC(s)
		served[i] = s.GetServiceInfo()
		for _, info := range served[i] {
			slices.SortFunc(info.Methods, func(a, b grpc.MethodInfo) int { return strings.Compare(a.Name, b.Name) })
		}
	}
	if len(served[0][accountName].Methods) != 2 || !reflect.DeepEqual(served[0], served[1]) {
		t.Errorf("bridged %v\ndirect  %v", served[1], served[0])
	}
}

// An interceptor may ask the implementation of the service for its own policy.
func TestInterceptorsSeeTheImplementation(t *testing.T) {
	account := &fake.Account{}
	for name, r := range map[string]registrar{"direct": direct(account), "bridged": bridged(t, account)} {
		var seen any
		policy := func(ctx context.Context, req any, info *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
			seen = info.Server
			return next(ctx, req)
		}
		if _, err := start(t, r, server.WithGRPCUnaryInterceptors(policy)).client.Show(t.Context(), &emptypb.Empty{}); err != nil {
			t.Error(err)
		}
		if seen != any(account) {
			t.Errorf("%s: the interceptor saw %T", name, seen)
		}
	}
}

// The method still runs when the call has ended, and the gRPC side may then do
// what it likes with the request.
func TestAnAbandonedMethodKeepsItsRequest(t *testing.T) {
	entered, release, got := make(chan struct{}), make(chan struct{}), make(chan string, 1)
	account := &fake.Account{OnRename: func(_ context.Context, req *testapi.RenameRequest) (*testapi.AccountResponse, error) {
		close(entered)
		<-release
		got <- strings.Join(req.GetTags(), " ")
		return &testapi.AccountResponse{}, nil
	}}
	abandon := func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			go func() { _ = next(ctx, spec, stream) }()
			<-entered
			return context.DeadlineExceeded
		}
	}
	reuse := func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		resp, err := next(ctx, req)
		req.(*testapi.RenameRequest).Tags[0] = "changed"
		close(release)
		return resp, err
	}
	r := start(t, bridged(t, account, abandon), server.WithGRPCUnaryInterceptors(reuse))
	if _, err := r.client.Rename(t.Context(), &testapi.RenameRequest{Tags: []string{"first"}}); err == nil {
		t.Error("the call succeeded")
	}
	if tags := <-got; tags != "first" {
		t.Errorf("the method read %q", tags)
	}
}

func TestRegisterRefuses(t *testing.T) {
	const workspace = "netgex.testapi.v1.Workspace"
	named := func(names ...string) []bridge.Service {
		services := make([]bridge.Service, len(names))
		for i, name := range names {
			services[i] = bridge.Service{Name: name, Implementation: &fake.Account{}}
		}
		return services
	}
	srv := connect.NewServer()
	testapiconnect.RegisterAccountHandler(srv, &fake.Account{})
	testapiconnect.RegisterWorkspaceHandler(srv, &fake.Workspace{})

	// Methods registered by hand may carry any schema.
	schemas := map[string]connect.Spec{}
	for spec := range srv.Specs() {
		schemas[spec.Procedure] = spec
	}
	byHand := func(show, watch string) *connect.Server {
		srv := connect.NewServer()
		for procedure, spec := range schemas {
			switch procedure {
			case testapiconnect.AccountShowProcedure:
				spec.Schema = schemas[show].Schema
			case testapiconnect.WorkspaceWatchProcedure:
				spec.Schema, spec.StreamType = schemas[watch].Schema, connect.StreamTypeUnary
			}
			srv.Register(connect.Method{Spec: spec})
		}
		return srv
	}
	other := byHand(testapiconnect.AccountRenameProcedure, testapiconnect.WorkspaceReadProcedure)

	for name, tc := range map[string]struct {
		srv      *connect.Server
		services []bridge.Service
		want     string
	}{
		"no services":           {srv, nil, "no services"},
		"no implementation":     {srv, []bridge.Service{{Name: accountName}}, "has no implementation"},
		"a stream":              {srv, named(accountName, workspace), "Workspace/Watch streams"},
		"a stream called unary": {other, named(workspace), "Workspace/Watch streams"},
		"another schema":        {other, named(accountName), "Account/Show has the schema of another method"},
		"an unknown service":    {srv, named(accountName, "netgex.testapi.v1.Acount"), "netgex.testapi.v1.Acount"},
		"a message":             {srv, named("netgex.testapi.v1.ReadRequest"), "is not a service"},
		"a service named twice": {srv, named(accountName, accountName), "named twice"},
		"not on the server":     {connect.NewServer(), named(accountName), "Account/Show is not registered"},
	} {
		g := grpc.NewServer()
		if err := bridge.Register(g, tc.srv, tc.services...); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: Register() = %v, want %q", name, err, tc.want)
		}
		if len(g.GetServiceInfo()) != 0 {
			t.Errorf("%s: something was registered", name)
		}
	}
}

// A connect error is an answer of its own, like a status is to gRPC. One that came from
// another service is not: the code of that call says nothing about this one.
func TestConnectErrors(t *testing.T) {
	own := connect.NewError(connect.CodeUnauthenticated, "sign in \xff first").
		WithDetail(&connect.ErrorDetail{Type: "google.protobuf.Empty"})
	for name, tt := range map[string]struct {
		err    error
		want   string // of the answer
		logged string // by the error mapper
	}{
		"own":           {own, "Unauthenticated sign in \uFFFD first", ""},
		"with a cause":  {own.WithCause(errors.New("private")), "Unauthenticated sign in \uFFFD first", own.Error() + ": private"},
		"remote":        {own.WithRemote(), "Internal internal error", "internal error: " + own.Error()},
		"inside":        {fmt.Errorf("outer: %w", own), "Internal internal error", "outer: " + own.Error()},
		"nil":           {(*connect.Error)(nil), "Internal internal error", "unknown"},
		"unimplemented": {connect.NewError(connect.CodeUnimplemented, ""), "Unimplemented ", ""},
	} {
		t.Run(name, func(t *testing.T) {
			seen, logged := make(chan error, 1), make(chan string, 1)
			lines := &log{}
			account := &fake.Account{OnShow: func(context.Context) (*testapi.AccountResponse, error) { return nil, tt.err }}
			r := start(t, bridged(t, account), server.WithLogger(slog.New(slog.NewTextHandler(lines, nil))),
				server.WithRequestLogging(true), server.WithRequestLogErrors(true),
				server.WithErrorMapper(server.ErrorMapperConfig{
					Log: func(_ context.Context, _ string, err error, _ []string) { logged <- err.Error() },
				}),
				server.WithGRPCUnaryInterceptors(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
					resp, err := next(ctx, req)
					seen <- err
					return resp, err
				}))
			_, err := r.client.Show(t.Context(), &emptypb.Empty{})
			got := status.Convert(err)
			if answer := got.Code().String() + " " + got.Message(); answer != tt.want {
				t.Errorf("the answer is %q, want %q", answer, tt.want)
			}
			if inner := <-seen; !errors.Is(inner, tt.err) {
				t.Errorf("an interceptor got %v without the error of the method", inner)
			}
			close(logged)
			if text := <-logged; text != tt.logged {
				t.Errorf("the mapper logged %q, want %q", text, tt.logged)
			}
			line := lines.String()
			if tt.logged != "" && !strings.Contains(line, strconv.Quote(tt.logged)) && !strings.Contains(line, "error="+tt.logged) {
				t.Errorf("the request log misses %q:\n%s", tt.logged, line)
			}
			if name == "own" && (len(got.Details()) != 1 || fmt.Sprintf("%T", got.Details()[0]) != "*emptypb.Empty") {
				t.Errorf("the details are %v", got.Details())
			}
		})
	}
}

// A server without an error mapper sends the text of an error it does not know.
func TestRemoteErrorsWithoutAMapper(t *testing.T) {
	account := &fake.Account{OnShow: func(context.Context) (*testapi.AccountResponse, error) {
		return nil, connect.NewError(connect.CodePermissionDenied, "secret of another service").WithRemote()
	}}
	srv := grpc.NewServer()
	bridged(t, account)(srv)
	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_, err = testapi.NewAccountClient(conn).Show(t.Context(), &emptypb.Empty{})
	if got := status.Convert(err); got.Code() != codes.Unknown || got.Message() != "internal error" {
		t.Errorf("the answer is %v", got)
	}
}

// log is a buffer for the lines of a running server.
type log struct {
	mu   sync.Mutex
	text strings.Builder
}

func (l *log) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *log) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

// A service whose contract uses the option of netgex is served without the methods it
// keeps in the process, and they need not be on the server at all.
func TestOnlyTheMethodsOfTheContract(t *testing.T) {
	srv := connect.NewServer()
	testapiconnect.RegisterLedgerHandler(srv, testapiconnect.UnimplementedLedgerHandler{})
	s := grpc.NewServer()
	service := bridge.Service{Name: testapiconnect.LedgerName, Implementation: struct{}{}}
	if err := bridge.Register(s, srv, service); err != nil {
		t.Fatal(err)
	}
	want := []grpc.MethodInfo{{Name: "Balance"}}
	if got := s.GetServiceInfo()[service.Name].Methods; !slices.Equal(got, want) {
		t.Errorf("methods %v, want %v", got, want)
	}

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.Serve(l) }()
	defer s.Stop()
	conn, err := grpc.NewClient("passthrough:///"+l.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := testapi.NewLedgerClient(conn)
	_, balance := client.Balance(t.Context(), &testapi.BalanceRequest{})
	_, post := client.Post(t.Context(), &testapi.PostRequest{})
	if balance == nil || !strings.Contains(balance.Error(), "Balance is not implemented") { // by the implementation
		t.Errorf("Balance: %v", balance)
	}
	if status.Code(post) != codes.Unimplemented || !strings.Contains(post.Error(), "unknown method Post") { // by gRPC
		t.Errorf("Post: %v", post)
	}
}

// A contract that opens a method on HTTP alone promises what cannot be kept: whoever
// reaches the gRPC server could call it there.
func TestHTTPAloneIsNotServed(t *testing.T) {
	options := &descriptorpb.MethodOptions{}
	proto.SetExtension(options, rpcv1.E_Method, &rpcv1.MethodOptions{Transports: []rpcv1.Transport{rpcv1.Transport_TRANSPORT_HTTP}})
	empty := proto.String(".google.protobuf.Empty")
	file, err := protodesc.NewFile(&descriptorpb.FileDescriptorProto{
		Name: proto.String("web.proto"), Package: proto.String("netgex.testweb.v1"), Syntax: proto.String("proto3"),
		Dependency: []string{"google/protobuf/empty.proto"},
		Service: []*descriptorpb.ServiceDescriptorProto{{Name: proto.String("Web"), Method: []*descriptorpb.MethodDescriptorProto{
			{Name: proto.String("Get"), InputType: empty, OutputType: empty, Options: options},
		}}},
	}, protoregistry.GlobalFiles)
	if err != nil {
		t.Fatal(err)
	}
	const name = "netgex.testweb.v1.Web"
	if _, err := protoregistry.GlobalFiles.FindDescriptorByName(name); err != nil { // with -count it is there
		if err := protoregistry.GlobalFiles.RegisterFile(file); err != nil {
			t.Fatal(err)
		}
	}
	srv := connect.NewServer()
	srv.Register(connect.Method{Spec: connect.Spec{Procedure: "/" + name + "/Get", Schema: file.Services().Get(0).Methods().Get(0)}})
	s := grpc.NewServer()
	err = bridge.Register(s, srv, bridge.Service{Name: name, Implementation: struct{}{}})
	if err == nil || !strings.Contains(err.Error(), "TRANSPORT_HTTP and not TRANSPORT_GRPC") || len(s.GetServiceInfo()) != 0 {
		t.Errorf("Register() = %v, services %v", err, s.GetServiceInfo())
	}
}
