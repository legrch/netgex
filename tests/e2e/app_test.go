package e2e

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/go-co-op/gocron/v2"
	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/auth"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/legrch/netgex/config"
	"github.com/legrch/netgex/errx"
	"github.com/legrch/netgex/interceptors/observe"
	"github.com/legrch/netgex/interceptors/recovery"
	"github.com/legrch/netgex/internal/testkit/testapi"
	"github.com/legrch/netgex/internal/testkit/testapi/fake"
	"github.com/legrch/netgex/internal/testkit/testapi/testapiconnect"
	"github.com/legrch/netgex/rpc"
	"github.com/legrch/netgex/scheduler"
	"github.com/legrch/netgex/scheduler/pglock"
	"github.com/legrch/netgex/server"
	"github.com/legrch/netgex/transports/cli"
	bridge "github.com/legrch/netgex/transports/grpc"
	"github.com/legrch/netgex/transports/mcp"
	"github.com/legrch/netgex/transports/schedule"
)

// This file is the program under test: a synthetic application put together the way
// the README tells an application to do it.

// Settings of the program, next to those netgex reads from the environment.
const (
	envMode     = "E2E_MODE" // serve, mcp or cli; without it the binary runs the tests
	envMCP      = "E2E_MCP_ADDRESS"
	envJob      = "E2E_JOB" // what the scheduled method is called with
	envDatabase = "E2E_DATABASE_URL"
	envLock     = "E2E_LOCK" // the ID of the lock of the job
	envBudget   = "E2E_BUDGET"
	envRelease  = "E2E_RELEASE" // a file: a slow call ends once it exists

	token    = "e2e-token"
	private  = "private-dependency-text"
	jobEvery = 100 * time.Millisecond
	held     = "the lock is held elsewhere"
)

var errInvalid = errx.Define(errx.Invalid, "e2e.netgex", "NAME_INVALID", "the name is not valid", errx.Text(private))

// behave gives a method the outcome its argument asks for.
func behave(ctx context.Context, argument string) error {
	switch argument {
	case "invalid":
		return fmt.Errorf("%s: %w", private, errInvalid)
	case "broken":
		return errors.New(private)
	case "panic":
		panic(private)
	case "hang":
		<-ctx.Done()
		return ctx.Err()
	case "slow":
		slog.Info("slow call started")
		for { // a call that ignores its context
			if _, err := os.Stat(os.Getenv(envRelease)); err == nil {
				return nil
			}
			time.Sleep(time.Millisecond)
		}
	}
	return nil
}

func run(mode string, args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))
	code, err := runMode(ctx, mode, args)
	if err != nil {
		slog.Error("the program failed", "error", err)
		return max(code, 1)
	}
	return code
}

func runMode(ctx context.Context, mode string, args []string) (int, error) {
	logPanic := func(_ context.Context, procedure string, value any, _ []byte) {
		slog.Error("panic", "procedure", procedure, "value", value)
	}
	srv := connect.NewServer(
		recovery.New(logPanic),
		observe.New(func(_ context.Context, call observe.Call) {
			slog.Info("call", "protocol", call.Protocol, "procedure", call.Procedure, "error", call.Err)
		}),
		recovery.New(logPanic),
		access,
	)
	var name atomic.Pointer[string]
	name.Store(new("one"))
	account := &fake.Account{
		OnShow: func(context.Context) (*testapi.AccountResponse, error) {
			return &testapi.AccountResponse{Name: *name.Load(), Plan: "free"}, nil
		},
		OnRename: func(ctx context.Context, req *testapi.RenameRequest) (*testapi.AccountResponse, error) {
			if err := behave(ctx, req.GetName()); err != nil {
				return nil, err
			}
			name.Store(new(req.GetName()))
			return &testapi.AccountResponse{Name: req.GetName(), Plan: "free"}, nil
		},
	}
	workspace := &fake.Workspace{OnApply: func(ctx context.Context, req *testapi.ApplyRequest) (*testapi.ApplyResponse, error) {
		slog.Info("apply started", "change", req.GetChange())
		return &testapi.ApplyResponse{Revision: 1}, behave(ctx, req.GetChange())
	}}
	testapiconnect.RegisterAccountHandler(srv, account)
	testapiconnect.RegisterWorkspaceHandler(srv, workspace)

	switch mode {
	case "cli":
		methods, err := bind(srv, testapiconnect.AccountShowProcedure, testapiconnect.WorkspaceApplyProcedure)
		if err != nil {
			return 1, err
		}
		commands, err := cli.New(methods)
		if err != nil {
			return 1, err
		}
		return commands.Run(ctx, args, os.Stdout, os.Stderr), nil
	case "mcp":
		tools, err := assistant(srv, func(ctx context.Context, _ *sdk.CallToolRequest) context.Context { return signIn(ctx) }, logPanic)
		if err != nil {
			return 1, err
		}
		return 0, tools.Run(ctx, &sdk.StdioTransport{})
	case "serve":
		go endWithTheTest()
		return 0, serve(ctx, srv, account, logPanic)
	}
	return 1, fmt.Errorf("unknown mode %q", mode)
}

// endWithTheTest ends the program when the test that started it is gone, killed for
// example, and its end of the pipe with it: nobody else would stop the program.
func endWithTheTest() {
	_, _ = io.Copy(io.Discard, os.Stdin)
	os.Exit(1)
}

func serve(ctx context.Context, srv *connect.Server, account *fake.Account, logPanic recovery.Report) error {
	session := func(ctx context.Context, req *sdk.CallToolRequest) context.Context {
		if req.Extra == nil || req.Extra.TokenInfo == nil {
			return ctx
		}
		return signIn(ctx)
	}
	tools, err := assistant(srv, session, logPanic)
	if err != nil {
		return err
	}
	processes := []server.Process{&assistantServer{tools: tools}}
	if change := os.Getenv(envJob); change != "" {
		jobs, closeJobs, err := scheduled(ctx, srv, change)
		if err != nil {
			return err
		}
		defer closeJobs()
		processes = append(processes, jobs)
	}
	cfg, err := config.LoadFromEnv("")
	if err != nil {
		return err
	}
	budget, err := time.ParseDuration(os.Getenv(envBudget))
	if err != nil {
		return err
	}
	return server.NewServer(
		server.WithConfig(cfg), // first: it replaces everything set before
		server.WithLogger(slog.Default()),
		server.WithServices(accounts{account, srv}),
		server.WithProcesses(processes...),
		server.WithErrorMapper(server.ErrorMapperConfig{}),
		server.WithDeadlines(server.DeadlinePolicy{Unary: budget}),
		server.WithRequestLogging(true),
		server.WithRequestLogErrors(true),
	).Run(ctx)
}

type signedIn struct{}

func signIn(ctx context.Context) context.Context { return context.WithValue(ctx, signedIn{}, true) }

// access lets an assistant in only with a session, and the schedule only to Apply.
func access(next connect.ServerFunc) connect.ServerFunc {
	return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
		info, _ := connect.CallInfoForServerContext(ctx)
		switch {
		case info.Protocol == "mcp" && ctx.Value(signedIn{}) == nil,
			info.Protocol == schedule.Protocol && spec.Procedure != testapiconnect.WorkspaceApplyProcedure:
			return errx.New(errx.Forbidden, "access denied")
		}
		return next(ctx, spec, stream)
	}
}

func bind(srv *connect.Server, procedures ...string) (map[string]rpc.Method, error) {
	return rpc.Bind(srv, func(m protoreflect.MethodDescriptor) string { return strings.ToLower(string(m.Name())) }, procedures...)
}

func assistant(
	srv *connect.Server, session func(context.Context, *sdk.CallToolRequest) context.Context, logPanic recovery.Report,
) (*sdk.Server, error) {
	methods, err := bind(srv, testapiconnect.AccountShowProcedure, testapiconnect.AccountRenameProcedure)
	if err != nil {
		return nil, err
	}
	tools := sdk.NewServer(&sdk.Implementation{Name: "e2e", Version: "1"}, nil)
	return tools, mcp.Add(tools, methods, map[string]mcp.Tool{
		"show":   {Description: "Shows the account", Output: []string{"name"}, Session: session},
		"rename": {Description: "Renames the account", Output: []string{"name"}, Session: session},
	}, logPanic)
}

func scheduled(ctx context.Context, srv *connect.Server, change string) (*scheduler.Scheduler, func(), error) {
	methods, err := bind(srv, testapiconnect.WorkspaceApplyProcedure)
	if err != nil {
		return nil, nil, err
	}
	apply, err := schedule.Func(methods["apply"], &testapi.ApplyRequest{Change: change})
	if err != nil {
		return nil, nil, err
	}
	var options []scheduler.Option
	done := func() {}
	if url := os.Getenv(envDatabase); url != "" {
		pool, err := pgxpool.New(ctx, url)
		if err != nil {
			return nil, nil, err
		}
		done = pool.Close
		options = append(options, scheduler.WithLocker(reporting{pglock.New(pool)}))
	}
	jobs, err := scheduler.New(slog.Default(), options...)
	if err != nil {
		return nil, done, err
	}
	lock, err := strconv.ParseInt(os.Getenv(envLock), 10, 64)
	if err != nil {
		return nil, done, err
	}
	err = jobs.AddJob(scheduler.Job{
		Name: "apply", Schedule: scheduler.Every(jobEvery), RunOnStart: true, LockID: lock, Fn: apply,
	})
	return jobs, done, err
}

// reporting logs that the lock was asked for and refused, so that a test can see it.
type reporting struct{ scheduler.Locker }

func (r reporting) Lock(ctx context.Context, name string) (gocron.Lock, error) {
	lock, err := r.Locker.Lock(ctx, name)
	if errors.Is(err, scheduler.ErrLocked) {
		slog.Info(held)
	}
	return lock, err
}

// accounts serves the account on gRPC and HTTP through the interceptors of srv.
type accounts struct {
	*fake.Account
	srv *connect.Server
}

func (a accounts) RegisterGRPC(s *grpc.Server) {
	if err := bridge.Register(s, a.srv, bridge.Service{Name: "netgex.testapi.v1.Account", Implementation: a.Account}); err != nil {
		panic(err)
	}
}

func (accounts) RegisterHTTP(ctx context.Context, mux *runtime.ServeMux, endpoint string, opts []grpc.DialOption) error {
	return testapi.RegisterAccountHandlerFromEndpoint(ctx, mux, endpoint, opts)
}

// assistantServer serves the tools over HTTP as a process of the server.
type assistantServer struct {
	tools    *sdk.Server
	listener net.Listener
	http     http.Server
}

func (s *assistantServer) PreRun(ctx context.Context) (err error) {
	verify := func(_ context.Context, got string, _ *http.Request) (*auth.TokenInfo, error) {
		if got != token {
			return nil, auth.ErrInvalidToken
		}
		return &auth.TokenInfo{UserID: "one", Expiration: time.Now().Add(time.Hour)}, nil
	}
	handler := sdk.NewStreamableHTTPHandler(
		func(*http.Request) *sdk.Server { return s.tools }, &sdk.StreamableHTTPOptions{Stateless: true},
	)
	s.http = http.Server{Handler: auth.RequireBearerToken(verify, nil)(handler), ReadHeaderTimeout: time.Second}
	s.listener, err = new(net.ListenConfig).Listen(ctx, "tcp", os.Getenv(envMCP))
	return err
}

func (s *assistantServer) Run(context.Context) error {
	if err := s.http.Serve(s.listener); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func (s *assistantServer) Shutdown(ctx context.Context) error { return s.http.Shutdown(ctx) }
