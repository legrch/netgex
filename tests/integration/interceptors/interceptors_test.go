// Package interceptors_test runs the shared interceptors together, in the order
// the documentation gives.
package interceptors_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/legrch/netgex/errx"
	"github.com/legrch/netgex/interceptors/deadline"
	"github.com/legrch/netgex/interceptors/observe"
	"github.com/legrch/netgex/interceptors/recovery"
	"github.com/legrch/netgex/internal/testkit/testapi"
	"github.com/legrch/netgex/internal/testkit/testapi/fake"
	"github.com/legrch/netgex/internal/testkit/testapi/testapiconnect"
	"github.com/legrch/netgex/rpc"
)

const apply = testapiconnect.WorkspaceApplyProcedure

// record is what the chain told the application.
type record struct {
	calls  []observe.Call
	panics []string
	stack  string
}

func (r *record) onPanic(_ context.Context, procedure string, value any, stack []byte) {
	r.panics = append(r.panics, procedure+" "+value.(string))
	r.stack = string(stack)
}

func (r *record) onCall(_ context.Context, call observe.Call) { r.calls = append(r.calls, call) }

// chain is the documented order around gate, which stands for the application's own.
func chain(t *testing.T, policy deadline.Policy, gate func(context.Context) error) (*record, *fake.Workspace, rpc.Method) {
	t.Helper()
	r, workspace := &record{}, &fake.Workspace{}
	limit, err := deadline.New(policy)
	if err != nil {
		t.Fatal(err)
	}
	gates := func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			if gate != nil {
				if err := gate(ctx); err != nil {
					return err
				}
			}
			return next(ctx, spec, stream)
		}
	}
	outer, inner, innermost := recovery.New(r.onPanic), recovery.New(r.onPanic), recovery.New(r.onPanic)
	srv := connect.NewServer(outer, observe.New(r.onCall), inner, limit, gates, innermost)
	testapiconnect.RegisterWorkspaceHandler(srv, workspace)
	methods, err := rpc.Bind(srv, func(protoreflect.MethodDescriptor) string { return "apply" }, apply)
	if err != nil {
		t.Fatal(err)
	}
	return r, workspace, methods["apply"]
}

func call(ctx context.Context, method rpc.Method) error {
	_, err := method.CallJSON(ctx, &connect.CallInfo{Protocol: "test"}, []byte(`{}`))
	return err
}

func TestEveryOutcomeIsObservedOnce(t *testing.T) {
	refused := errx.New(errx.Forbidden, "refused")
	private := errors.New("private")
	for name, tc := range map[string]struct {
		gate   func(context.Context) error
		method error
		panics string // where the method or the gate panics
		want   error
	}{
		"success":             {},
		"refused by a gate":   {gate: func(context.Context) error { return refused }, want: refused},
		"failed":              {method: private, want: private},
		"panic in a gate":     {gate: func(context.Context) error { panic("gate") }, panics: "gate", want: recovery.ErrPanic},
		"panic in the method": {panics: "method", want: recovery.ErrPanic},
	} {
		t.Run(name, func(t *testing.T) {
			r, workspace, method := chain(t, deadline.Policy{}, tc.gate)
			workspace.OnApply = func(context.Context, *testapi.ApplyRequest) (*testapi.ApplyResponse, error) {
				if tc.panics == "method" {
					panic("method")
				}
				return &testapi.ApplyResponse{}, tc.method
			}
			if err := call(t.Context(), method); err != tc.want { //nolint:errorlint // the very same error
				t.Errorf("err = %v, want %v", err, tc.want)
			}
			for i := range r.calls {
				r.calls[i].Duration = 0
			}
			if want := []observe.Call{{Procedure: apply, Protocol: "test", Err: tc.want}}; !reflect.DeepEqual(r.calls, want) {
				t.Errorf("observed %+v", r.calls)
			}
			if tc.panics == "" && len(r.panics) == 0 {
				return
			}
			if len(r.panics) != 1 || r.panics[0] != apply+" "+tc.panics || !strings.Contains(r.stack, "interceptors_test.go") {
				t.Errorf("panics %q, stack %s", r.panics, r.stack)
			}
			if _, ok := errx.Find(recovery.ErrPanic); ok {
				t.Error("a panic is classified")
			}
		})
	}
}

func TestDeadline(t *testing.T) {
	own, over := errors.New("own"), context.DeadlineExceeded
	limits := func(limit time.Duration) map[string]time.Duration { return map[string]time.Duration{apply: limit} }
	for name, tc := range map[string]struct {
		policy  deadline.Policy
		caller  time.Duration // zero: none
		works   time.Duration
		answers error // what the method returns when it ends
		want    error
		took    time.Duration
	}{
		"in time":          {deadline.Policy{Default: time.Second}, 0, time.Millisecond, own, own, time.Millisecond},
		"over the default": {deadline.Policy{Default: time.Second}, 0, time.Hour, own, over, time.Second},
		"over its own": {
			deadline.Policy{Default: time.Hour, Procedures: limits(time.Second)},
			0, time.Minute, own, over, time.Second},
		"no limit for the method":     {deadline.Policy{Default: time.Second, Procedures: limits(0)}, 0, time.Minute, own, own, time.Minute},
		"no policy":                   {deadline.Policy{}, 0, time.Minute, own, own, time.Minute},
		"the caller's ends first":     {deadline.Policy{Default: time.Hour}, time.Second, time.Minute, own, own, time.Second},
		"success after the limit too": {deadline.Policy{Default: time.Second}, 0, time.Hour, nil, over, time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, workspace, method := chain(t, tc.policy, nil)
				workspace.OnApply = func(ctx context.Context, _ *testapi.ApplyRequest) (*testapi.ApplyResponse, error) {
					select {
					case <-ctx.Done():
					case <-time.After(tc.works):
					}
					return &testapi.ApplyResponse{}, tc.answers
				}
				ctx := t.Context()
				if tc.caller > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.caller)
					defer cancel()
				}
				start := time.Now()
				err := call(ctx, method)
				if took := time.Since(start); !errors.Is(err, tc.want) || took != tc.took {
					t.Errorf("err = %v after %s, want %v after %s", err, took, tc.want, tc.took)
				}
				if len(r.calls) != 1 || r.calls[0].Duration != tc.took {
					t.Errorf("observed %+v", r.calls)
				}
			})
		})
	}
	if _, err := deadline.New(deadline.Policy{Default: -1}); err == nil {
		t.Error("a negative default was accepted")
	}
	if _, err := deadline.New(deadline.Policy{Procedures: limits(-1)}); err == nil || !strings.Contains(err.Error(), apply) {
		t.Errorf("a negative limit: %v", err)
	}
}

// An interceptor that used up the limit and lets the call pass all the same must not
// start a method that has no time left.
func TestDeadlineBeforeTheMethod(t *testing.T) {
	for name, tc := range map[string]struct {
		waits time.Duration
		want  error
		calls int64
	}{
		"in time": {time.Millisecond, nil, 1},
		"over":    {time.Minute, context.DeadlineExceeded, 0},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, workspace, method := chain(t, deadline.Policy{Default: time.Second}, func(context.Context) error {
					time.Sleep(tc.waits)
					return nil
				})
				if err := call(t.Context(), method); !errors.Is(err, tc.want) || workspace.Calls.Load() != tc.calls {
					t.Errorf("err = %v, the method ran %d times", err, workspace.Calls.Load())
				}
				if len(r.calls) != 1 || !errors.Is(r.calls[0].Err, tc.want) {
					t.Errorf("observed %+v", r.calls)
				}
			})
		})
	}
}

// Over HTTP a response that was sent cannot be taken back, so the client and
// observe agree only if it is held until the call is decided.
func TestDeadlineOverHTTP(t *testing.T) {
	limit, err := deadline.New(deadline.Policy{Procedures: map[string]time.Duration{apply: 20 * time.Millisecond}})
	if err != nil {
		t.Fatal(err)
	}
	r, workspace := &record{}, &fake.Workspace{}
	workspace.OnApply = func(ctx context.Context, _ *testapi.ApplyRequest) (*testapi.ApplyResponse, error) {
		<-ctx.Done()
		return &testapi.ApplyResponse{Revision: 1}, nil
	}
	srv, mux := connect.NewServer(recovery.New(r.onPanic), observe.New(r.onCall), limit), http.NewServeMux()
	testapiconnect.RegisterWorkspaceHandler(srv, workspace)
	connecthttp.Mount(mux, srv)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	client := testapiconnect.NewWorkspaceClient(connect.NewClient(connecthttp.NewTransport(ts.Client(), ts.URL)))

	if resp, err := client.Apply(t.Context(), &testapi.ApplyRequest{}); connect.CodeOf(err) != connect.CodeDeadlineExceeded {
		t.Errorf("a late success reached the client: %v, %v", resp, err)
	}
	if _, err := client.Read(t.Context(), &testapi.ReadRequest{}); err != nil {
		t.Error(err)
	}
	ts.Close() // waits for the handlers, which report after they answered
	if len(r.calls) != 2 || !errors.Is(r.calls[0].Err, context.DeadlineExceeded) || r.calls[1].Err != nil {
		t.Errorf("observed %+v", r.calls)
	}
}

// sink is a stream that records what reaches the transport.
type sink struct{ got []string }

func (*sink) Receive(any) error    { return nil }
func (s *sink) SendHeaders() error { s.got = append(s.got, "headers"); return nil }
func (s *sink) Send(msg any) error { s.got = append(s.got, msg.(string)); return nil }

// deadline sends the response itself, so a panic of the transport comes from there.
type brokenSink struct{ sink }

func (*brokenSink) Send(any) error { panic("send") }

func TestAPanicOfTheTransportIsObserved(t *testing.T) {
	r := &record{}
	limit, err := deadline.New(deadline.Policy{Default: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	srv := connect.NewServer(recovery.New(r.onPanic), observe.New(r.onCall), recovery.New(r.onPanic), limit)
	testapiconnect.RegisterWorkspaceHandler(srv, &fake.Workspace{})
	err = srv.Call(t.Context(), apply, &connect.CallInfo{}, &brokenSink{})
	if !errors.Is(err, recovery.ErrPanic) || len(r.panics) != 1 || len(r.calls) != 1 || !errors.Is(r.calls[0].Err, recovery.ErrPanic) {
		t.Errorf("err = %v, panics %q, observed %+v", err, r.panics, r.calls)
	}
}
