package schedule_test

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/legrch/netgex/internal/testkit/testapi"
	"github.com/legrch/netgex/internal/testkit/testapi/fake"
	"github.com/legrch/netgex/internal/testkit/testapi/testapiconnect"
	"github.com/legrch/netgex/rpc"
	"github.com/legrch/netgex/scheduler"
	"github.com/legrch/netgex/transports/schedule"
)

const wait = 5 * time.Second

func bind(t *testing.T, workspace *fake.Workspace, interceptors ...connect.ServerInterceptor) rpc.Method {
	t.Helper()
	srv := connect.NewServer(interceptors...)
	testapiconnect.RegisterWorkspaceHandler(srv, workspace)
	name := func(m protoreflect.MethodDescriptor) string { return string(m.Name()) }
	methods, err := rpc.Bind(srv, name, testapiconnect.WorkspaceApplyProcedure)
	if err != nil {
		t.Fatal(err)
	}
	return methods["Apply"]
}

func TestFuncRefuses(t *testing.T) {
	apply := bind(t, &fake.Workspace{})
	for name, tc := range map[string]struct {
		method  rpc.Method
		request proto.Message
		want    string
	}{
		"a method that is not bound": {rpc.Method{}, &testapi.ApplyRequest{}, "not bound"},
		"no request":                 {apply, nil, "netgex.testapi.v1.Workspace.Apply has no request"},
		"a nil request":              {apply, (*testapi.ApplyRequest)(nil), "netgex.testapi.v1.Workspace.Apply has no request"},
		"a request of another method": {
			apply, &testapi.ReadRequest{}, "takes netgex.testapi.v1.ApplyRequest, not netgex.testapi.v1.ReadRequest",
		},
		"a request that is not valid": {apply, &testapi.ApplyRequest{Change: "\xff"}, "invalid UTF-8"},
	} {
		t.Run(name, func(t *testing.T) {
			if fn, err := schedule.Func(tc.method, tc.request); err == nil || !strings.Contains(err.Error(), tc.want) || fn != nil {
				t.Errorf("Func() = %v, want %q", err, tc.want)
			}
		})
	}
}

// Neither the caller nor a run changes the request of a later run.
func TestEveryRunGetsItsOwnRequest(t *testing.T) {
	var seen []string
	workspace := &fake.Workspace{OnApply: func(_ context.Context, req *testapi.ApplyRequest) (*testapi.ApplyResponse, error) {
		seen = append(seen, req.GetChange())
		req.Change = "changed by a run"
		return &testapi.ApplyResponse{}, nil
	}}
	request := &testapi.ApplyRequest{Change: "nightly"}
	fn, err := schedule.Func(bind(t, workspace), request)
	if err != nil {
		t.Fatal(err)
	}
	request.Change = "changed by the caller"
	for range 2 {
		if details, err := fn(t.Context()); details != nil || err != nil {
			t.Errorf("run = %v, %v", details, err)
		}
	}
	if got := strings.Join(seen, ","); got != "nightly,nightly" {
		t.Errorf("requests %q", got)
	}
}

// A run on a real scheduler passes the interceptors, which know where it came
// from, and its error reaches the audit as the method returned it.
func TestAScheduledCall(t *testing.T) {
	failure := errors.New("private cause")
	for name, tc := range map[string]struct {
		refuse  bool
		method  func(context.Context) error
		timeout time.Duration
		status  scheduler.RunStatus
		message string
		calls   int64
	}{
		"success": {method: func(context.Context) error { return nil }, status: scheduler.RunStatusSuccess, calls: 1},
		"failure": {method: func(context.Context) error { return failure }, status: scheduler.RunStatusError, message: "private cause", calls: 1},
		"refused": {refuse: true, status: scheduler.RunStatusError, message: "refused"},
		"timeout": {
			method:  func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() },
			timeout: 20 * time.Millisecond, status: scheduler.RunStatusError, message: "context deadline exceeded", calls: 1,
		},
		"panic": {
			method: func(context.Context) error { panic("boom") },
			status: scheduler.RunStatusPanic, message: "panic: a value of type string", calls: 1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			access := func(next connect.ServerFunc) connect.ServerFunc {
				return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
					info, ok := connect.CallInfoForServerContext(ctx)
					if !ok || info.Protocol != schedule.Protocol || info.Spec.Procedure != testapiconnect.WorkspaceApplyProcedure {
						t.Errorf("call info %+v", info)
					}
					if tc.refuse {
						return errors.New("refused")
					}
					return next(ctx, spec, stream)
				}
			}
			workspace := &fake.Workspace{OnApply: func(ctx context.Context, _ *testapi.ApplyRequest) (*testapi.ApplyResponse, error) {
				return &testapi.ApplyResponse{}, tc.method(ctx)
			}}
			fn, err := schedule.Func(bind(t, workspace, access), &testapi.ApplyRequest{Change: "nightly"})
			if err != nil {
				t.Fatal(err)
			}
			finished := make(audit, 1)
			jobs, err := scheduler.New(slog.New(slog.DiscardHandler), scheduler.WithAuditLogger(finished))
			if err != nil {
				t.Fatal(err)
			}
			job := scheduler.Job{Name: "apply", Schedule: scheduler.Every(time.Hour), RunOnStart: true, Timeout: tc.timeout, Fn: fn}
			if err := jobs.AddJob(job); err != nil {
				t.Fatal(err)
			}
			ran := make(chan error, 1)
			go func() { ran <- jobs.Run(t.Context()) }()
			select {
			case got := <-finished:
				if want := (outcome{tc.status, tc.message, nil}); got != want {
					t.Errorf("outcome %+v, want %+v", got, want)
				}
			case <-time.After(wait):
				t.Fatal("the job did not finish")
			}
			if err := errors.Join(jobs.Shutdown(t.Context()), <-ran); err != nil {
				t.Error(err)
			}
			if calls := workspace.Calls.Load(); calls != tc.calls {
				t.Errorf("the method ran %d times", calls)
			}
		})
	}
}

type outcome struct {
	status  scheduler.RunStatus
	message string
	details any
}

type audit chan outcome

func (audit) LogStart(context.Context, string, time.Time) (int64, error) { return 1, nil }

func (a audit) LogFinish(_ context.Context, _ int64, status scheduler.RunStatus, _ int64, message string, details any) error {
	a <- outcome{status, message, details}
	return nil
}

// bound binds the methods of the ledger with a name function that does not look at the
// option of the contract.
func bound(t *testing.T, ledger *fake.Ledger, name, procedure string) map[string]rpc.Method {
	t.Helper()
	srv := connect.NewServer()
	testapiconnect.RegisterLedgerHandler(srv, ledger)
	methods, err := rpc.Bind(srv, func(protoreflect.MethodDescriptor) string { return name }, procedure)
	if err != nil {
		t.Fatal(err)
	}
	return methods
}

func TestTheContractClosesAJob(t *testing.T) {
	ledger := &fake.Ledger{}
	method := bound(t, ledger, "post", testapiconnect.LedgerPostProcedure)["post"]
	fn, err := schedule.Func(method, &testapi.PostRequest{})
	if fn != nil || err == nil || !strings.Contains(err.Error(), "Post has the option netgex.api.internal and not netgex.api.schedule") {
		t.Errorf("Func() = %v", err)
	}
	if ledger.Posts.Load() != 0 {
		t.Error("the method ran")
	}
	audit := bound(t, ledger, "audit", testapiconnect.LedgerAuditProcedure)["audit"]
	if _, err := schedule.Func(audit, &testapi.BalanceRequest{}); err != nil {
		t.Errorf("an internal method with a schedule: %v", err)
	}
}
