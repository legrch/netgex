package rpc_test

import (
	"context"
	"errors"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/legrch/netgex/errx"
	"github.com/legrch/netgex/internal/testkit/testapi"
	"github.com/legrch/netgex/internal/testkit/testapi/fake"
	"github.com/legrch/netgex/internal/testkit/testapi/testapiconnect"
	"github.com/legrch/netgex/rpc"
)

const (
	read  = testapiconnect.WorkspaceReadProcedure
	apply = testapiconnect.WorkspaceApplyProcedure
)

var errDenied = errx.Define(errx.Forbidden, "test", "denied", "access denied")

func byName(m protoreflect.MethodDescriptor) string { return strings.ToLower(string(m.Name())) }

func serve(t *testing.T, chain ...connect.ServerInterceptor) (workspace *fake.Workspace, methods map[string]rpc.Method) {
	t.Helper()
	srv := connect.NewServer(chain...)
	workspace = &fake.Workspace{}
	testapiconnect.RegisterWorkspaceHandler(srv, workspace)
	methods, err := rpc.Bind(srv, byName, read, apply)
	if err != nil {
		t.Fatal(err)
	}
	return workspace, methods
}

// before runs check in front of every call.
func before(check func(context.Context, connect.Spec) error) connect.ServerInterceptor {
	return func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			if err := check(ctx, spec); err != nil {
				return err
			}
			return next(ctx, spec, stream)
		}
	}
}

func TestBind(t *testing.T) {
	srv := connect.NewServer()
	testapiconnect.RegisterWorkspaceHandler(srv, &fake.Workspace{})
	srv.Register(connect.Method{Spec: connect.Spec{Procedure: "/other/Method"}})

	methods, err := rpc.Bind(srv, byName, apply)
	if err != nil {
		t.Fatal(err)
	}
	if got := methods["apply"]; len(methods) != 1 || got.Spec().Procedure != apply || got.Descriptor().Name() != "Apply" {
		t.Errorf("Bind() = %v", methods)
	}

	closed := func(m protoreflect.MethodDescriptor) string {
		if m.Name() == "Apply" {
			return ""
		}
		return "same"
	}
	for name, tc := range map[string]struct {
		open []string
		want string
	}{
		"not registered":    {[]string{read, "/netgex.testapi.v1.Workspace/Raed"}, "/netgex.testapi.v1.Workspace/Raed is not registered"},
		"stream":            {[]string{testapiconnect.WorkspaceWatchProcedure}, "Watch is not a unary protobuf method"},
		"not protobuf":      {[]string{"/other/Method"}, "/other/Method is not a unary protobuf method"},
		"closed by the API": {[]string{apply}, "Apply has no name on this transport"},
		"one name for two":  {[]string{read, testapiconnect.WorkspaceSearchProcedure}, `"same" names both ` + read},
	} {
		t.Run(name, func(t *testing.T) {
			methods, err := rpc.Bind(srv, closed, tc.open...)
			if err == nil || !strings.Contains(err.Error(), tc.want) || methods != nil {
				t.Errorf("Bind() = %v, %v, want %q", methods, err, tc.want)
			}
		})
	}
}

func TestCallRunsTheChainOnce(t *testing.T) {
	var steps []string
	step := func(name string) connect.ServerInterceptor {
		return before(func(_ context.Context, spec connect.Spec) error {
			steps = append(steps, name+" "+spec.Procedure)
			return nil
		})
	}
	workspace, methods := serve(t, step("outer"), step("inner"))
	workspace.OnRead = func(ctx context.Context, req *testapi.ReadRequest) (*testapi.ReadResponse, error) {
		info, _ := connect.CallInfoForServerContext(ctx)
		return &testapi.ReadResponse{Content: info.Protocol + " " + req.GetWorkspaceId()}, nil
	}
	info := &connect.CallInfo{Protocol: "pipe"}
	resp, err := methods["read"].Call(t.Context(), info, func(req proto.Message) error {
		req.(*testapi.ReadRequest).WorkspaceId = "w1"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := resp.(*testapi.ReadResponse).GetContent(); got != "pipe w1" {
		t.Errorf("response %q", got)
	}
	if want := []string{"outer " + read, "inner " + read}; !slices.Equal(steps, want) || workspace.Calls.Load() != 1 {
		t.Errorf("steps %v, calls %d", steps, workspace.Calls.Load())
	}
}

func TestCallJSON(t *testing.T) {
	workspace, methods := serve(t)
	for name, tc := range map[string]struct {
		body string
		ok   bool
	}{
		"request":         {`{"workspaceId":"w1","offset":"0"}`, true},
		"no fields":       {`{}`, true},
		"empty":           {``, false},
		"null":            {`null`, false},
		"malformed":       {`{"workspaceId":`, false},
		"two values":      {`{}{}`, false},
		"unknown field":   {`{"workspaceId":"w1","account":"other"}`, false},
		"repeated field":  {`{"workspaceId":"w1","workspaceId":"w2"}`, false},
		"wrong type":      {`{"workspaceId":1}`, false},
		"number too big":  {`{"length":4294967296}`, false},
		"negative number": {`{"offset":"-1"}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			calls := workspace.Calls.Load()
			resp, err := methods["read"].CallJSON(t.Context(), nil, []byte(tc.body))
			ran := workspace.Calls.Load() - calls
			if tc.ok && (err != nil || ran != 1) {
				t.Errorf("CallJSON() = %v, ran %d times", err, ran)
			}
			if !tc.ok && (!rpc.IsInvalidParams(err) || resp != nil || ran != 0) {
				t.Errorf("CallJSON() = %v, %v, ran %d times", resp, err, ran)
			}
		})
	}
	resp, err := methods["read"].CallJSON(t.Context(), nil, []byte(`{"offset":"0"}`))
	if err != nil || resp.(*testapi.ReadResponse).Offset == nil {
		t.Errorf("a zero offset was taken for no offset: %v, %v", resp, err)
	}
}

func TestErrorsComeBackAsTheyAre(t *testing.T) {
	cause := errors.New("private")
	refusal := errDenied.Cause(cause)
	workspace, methods := serve(t)
	workspace.OnApply = func(context.Context, *testapi.ApplyRequest) (*testapi.ApplyResponse, error) { return nil, refusal }
	_, err := methods["apply"].CallJSON(t.Context(), nil, []byte(`{}`))
	if err != refusal { //nolint:errorlint // the very same error, not one that matches
		t.Errorf("CallJSON() = %v", err)
	}
	if found, ok := errx.Find(err); !ok || !errors.Is(found, errDenied) || !errors.Is(err, cause) {
		t.Errorf("Find() = %v, %v", found, ok)
	}
}

// A refused caller must not learn whether its request was well formed.
func TestAGateRunsBeforeTheRequestIsRead(t *testing.T) {
	workspace, methods := serve(t, before(func(context.Context, connect.Spec) error { return errDenied }))
	for _, body := range []string{`{}`, `{"nope":1}`, `not json`} {
		if _, err := methods["apply"].CallJSON(t.Context(), nil, []byte(body)); !errors.Is(err, errDenied) || rpc.IsInvalidParams(err) {
			t.Errorf("%s: %v", body, err)
		}
	}
	if workspace.Calls.Load() != 0 {
		t.Error("the method ran")
	}
}

func TestWrongUseIsAnError(t *testing.T) {
	if _, err := (rpc.Method{}).CallJSON(t.Context(), nil, []byte(`{}`)); err == nil {
		t.Error("a method missing from the map was called")
	}
	silent := func(connect.ServerFunc) connect.ServerFunc {
		return func(context.Context, connect.Spec, connect.ServerStream) error { return nil }
	}
	if _, methods := serve(t, silent); true {
		if resp, err := methods["apply"].Call(t.Context(), nil, func(proto.Message) error { return nil }); err == nil {
			t.Errorf("no response became %v", resp)
		}
	}
	workspace, methods := serve(t)
	workspace.OnApply = func(context.Context, *testapi.ApplyRequest) (*testapi.ApplyResponse, error) {
		return nil, nil // the mistake under test
	}
	if resp, err := methods["apply"].CallJSON(t.Context(), nil, []byte(`{}`)); err == nil {
		t.Errorf("a nil response became %v", resp)
	}
	twice := func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			if err := next(ctx, spec, stream); err != nil {
				return err
			}
			return stream.Send(&testapi.ApplyResponse{})
		}
	}
	if _, methods := serve(t, twice); true {
		if _, err := methods["apply"].CallJSON(t.Context(), nil, []byte(`{}`)); err == nil {
			t.Error("two responses became one")
		}
	}
}

func TestCallsAreIndependent(t *testing.T) {
	const parallel = 32
	workspace, methods := serve(t)
	var inside sync.WaitGroup
	inside.Add(parallel)
	workspace.OnRead = func(_ context.Context, req *testapi.ReadRequest) (*testapi.ReadResponse, error) {
		inside.Done()
		inside.Wait() // returns only when all the calls are here at once
		return &testapi.ReadResponse{Content: req.GetWorkspaceId()}, nil
	}
	var wg sync.WaitGroup
	for i := range parallel {
		id := strings.Repeat("w", i+1)
		wg.Go(func() {
			resp, err := methods["read"].CallJSON(t.Context(), nil, []byte(`{"workspaceId":"`+id+`"}`))
			if err != nil || resp.(*testapi.ReadResponse).GetContent() != id {
				t.Errorf("%s got %v, %v", id, resp, err)
			}
		})
	}
	wg.Wait()
}

// An interceptor may stop waiting for a method that ignores cancellation. The
// method then ends after CallJSON returned; the race detector watches this test.
func TestCallAbandonedByAnInterceptor(t *testing.T) {
	var late sync.WaitGroup
	impatient := func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			late.Go(func() { _ = next(ctx, spec, stream) })
			<-ctx.Done()
			return ctx.Err()
		}
	}
	workspace, methods := serve(t, impatient)
	release := make(chan struct{})
	workspace.OnApply = func(context.Context, *testapi.ApplyRequest) (*testapi.ApplyResponse, error) {
		<-release
		return &testapi.ApplyResponse{}, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	_, err := methods["apply"].CallJSON(ctx, nil, []byte(`{}`))
	close(release)
	late.Wait()
	if _, classified := errx.Find(err); !errors.Is(err, context.DeadlineExceeded) || classified {
		t.Errorf("CallJSON() = %v, want an unclassified deadline", err)
	}
}

// A call that waited in an interceptor for too long does not start its method.
func TestACancelledCallDoesNotStart(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	workspace, methods := serve(t, before(func(context.Context, connect.Spec) error {
		cancel()
		return nil
	}))
	decoded := false
	_, err := methods["apply"].Call(ctx, nil, func(proto.Message) error { decoded = true; return nil })
	if !errors.Is(err, context.Canceled) || decoded || workspace.Calls.Load() != 0 {
		t.Errorf("Call() = %v, decoded: %v, ran %d times", err, decoded, workspace.Calls.Load())
	}
	// Not even its JSON is looked at.
	if _, err := methods["apply"].CallJSON(ctx, nil, []byte(`{`)); !errors.Is(err, context.Canceled) || rpc.IsInvalidParams(err) {
		t.Errorf("CallJSON() = %v", err)
	}
}

// The transport reuses its buffer once CallJSON returned. A method that an
// interceptor abandoned before it read the request must not read the next one.
func TestNoRequestIsReadAfterTheCallEnded(t *testing.T) {
	var late sync.WaitGroup
	release := make(chan struct{})
	abandon := func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			late.Go(func() {
				<-release
				_ = next(ctx, spec, stream)
			})
			return context.DeadlineExceeded
		}
	}
	workspace, methods := serve(t, abandon)
	body := []byte(`{"change":"first"}`)
	if _, err := methods["apply"].CallJSON(t.Context(), nil, body); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("CallJSON() = %v", err)
	}
	copy(body, `{"change":"other"}`)
	close(release)
	late.Wait()
	if workspace.Calls.Load() != 0 {
		t.Error("the method ran with the request of another call")
	}
}

// The same end of the call, met while the request is being read.
func TestTheCallWaitsForItsDecoder(t *testing.T) {
	var late sync.WaitGroup
	decoding := make(chan struct{})
	abandon := func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			late.Go(func() { _ = next(ctx, spec, stream) })
			<-decoding
			return context.DeadlineExceeded
		}
	}
	_, methods := serve(t, abandon)
	done := false // unguarded: the race detector reports a decoder that outlives Call
	_, err := methods["apply"].Call(t.Context(), nil, func(proto.Message) error {
		close(decoding)
		time.Sleep(10 * time.Millisecond)
		done = true
		return nil
	})
	if err == nil || !done {
		t.Errorf("Call() = %v, decoder done: %v", err, done)
	}
	late.Wait()
}

func TestCallInfoBelongsToTheCall(t *testing.T) {
	var seen []string
	look := func(ctx context.Context) *connect.CallInfo {
		info, ok := connect.CallInfoForServerContext(ctx)
		if !ok {
			t.Fatal("no call info")
		}
		seen = append(seen, info.Spec.Procedure+" "+info.RequestHeader().Get("tenant"))
		return info
	}
	workspace, methods := serve(t, before(func(ctx context.Context, _ connect.Spec) error { look(ctx); return nil }))
	workspace.OnApply = func(ctx context.Context, _ *testapi.ApplyRequest) (*testapi.ApplyResponse, error) {
		info := look(ctx)
		info.ResponseHeader().Set("late", "1")
		info.RequestHeader().Set("tenant", "changed")
		return &testapi.ApplyResponse{}, nil
	}
	stale := &connect.CallInfo{Spec: connect.Spec{Procedure: read}}
	stale.RequestHeader().Set("tenant", "one")
	for _, info := range []*connect.CallInfo{stale, {}, nil} {
		seen = nil
		if _, err := methods["apply"].CallJSON(t.Context(), info, []byte(`{}`)); err != nil {
			t.Fatal(err)
		}
		if len(seen) != 2 || seen[0] != seen[1] || !strings.HasPrefix(seen[0], apply+" ") {
			t.Errorf("the chain saw %q", seen)
		}
	}
	if stale.Spec.Procedure != read || stale.RequestHeader().Get("tenant") != "one" || stale.ResponseHeader().Get("late") != "" {
		t.Error("the caller's info changed")
	}
}

// The method took effect and then failed on a call of its own. A transport that
// took this for invalid params would tell the client that nothing happened.
func TestNestedInvalidParams(t *testing.T) {
	refused := errx.New(errx.Invalid, "refused")
	for name, wrap := range map[string]func(error) error{
		"as it is":   func(err error) error { return err },
		"wrapped":    func(err error) error { return errors.Join(err) },
		"classified": func(err error) error { return refused.Cause(err) },
	} {
		t.Run(name, func(t *testing.T) {
			workspace, methods := serve(t)
			workspace.OnApply = func(ctx context.Context, _ *testapi.ApplyRequest) (*testapi.ApplyResponse, error) {
				_, err := methods["read"].CallJSON(ctx, nil, []byte(`nope`))
				if !rpc.IsInvalidParams(err) {
					t.Errorf("the nested call returned %v", err)
				}
				return nil, wrap(err)
			}
			_, err := methods["apply"].CallJSON(t.Context(), nil, []byte(`{}`))
			if err == nil || rpc.IsInvalidParams(err) || workspace.Calls.Load() != 1 {
				t.Errorf("CallJSON() = %v, calls %d", err, workspace.Calls.Load())
			}
			if _, ok := errx.Find(err); ok != (name == "classified") {
				t.Errorf("classified: %v", ok)
			}
		})
	}
}

// A program with one pipe must not link a gRPC or an HTTP server.
func TestDependencies(t *testing.T) {
	out, err := exec.CommandContext(t.Context(), "go", "list", "-deps", ".", "../transports/cli").Output()
	if err != nil {
		t.Fatal(err)
	}
	for dep := range strings.Lines(string(out)) {
		if dep = strings.TrimSpace(dep); dep == "net/http" || strings.HasPrefix(dep, "google.golang.org/grpc") {
			t.Errorf("depends on %s", dep)
		}
	}
}

// Any body either is a request, and the method gets exactly that request once, or
// is reported as invalid params and never reaches the method.
func FuzzCallJSON(f *testing.F) {
	for _, body := range []string{
		`{"workspaceId":"w1","offset":"0","length":1,"since":"-1","depth":-1,"hidden":true,"mode":"MODE_FAST"}`,
		`{}`, ``, `null`, `[]`, `{}{}`, `{"offset":"-1"}`, `{"length":4294967296}`, `{"length":1e3}`,
		`{"workspaceId":"w1","workspaceId":"w2"}`, `{"workspaceId":"\ud800"}`, "{\"workspaceId\":\"\xff\"}", `{"other":1}`,
	} {
		f.Add([]byte(body))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		workspace, methods := serve(t)
		var got *testapi.ReadRequest
		workspace.OnRead = func(_ context.Context, req *testapi.ReadRequest) (*testapi.ReadResponse, error) {
			got = req
			return &testapi.ReadResponse{}, nil
		}
		want := &testapi.ReadRequest{}
		valid := protojson.Unmarshal(body, want) == nil

		resp, err := methods["read"].CallJSON(t.Context(), nil, body)
		if calls := workspace.Calls.Load(); valid && (err != nil || calls != 1 || !proto.Equal(got, want)) {
			t.Errorf("CallJSON(%q) = %v, the method ran %d times with %v", body, err, calls, got)
		} else if !valid && (!rpc.IsInvalidParams(err) || resp != nil || calls != 0) {
			t.Errorf("CallJSON(%q) = %v, %v, the method ran %d times", body, resp, err, calls)
		}
	})
}
