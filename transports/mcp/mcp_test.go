package mcp_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/auth"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	_ "google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
	_ "google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/legrch/netgex/errx"
	"github.com/legrch/netgex/interceptors/recovery"
	"github.com/legrch/netgex/internal/testkit/testapi"
	"github.com/legrch/netgex/internal/testkit/testapi/fake"
	"github.com/legrch/netgex/internal/testkit/testapi/testapiconnect"
	"github.com/legrch/netgex/rpc"
	"github.com/legrch/netgex/transports/mcp"
)

const (
	read   = testapiconnect.WorkspaceReadProcedure
	apply  = testapiconnect.WorkspaceApplyProcedure
	search = testapiconnect.WorkspaceSearchProcedure
)

type account struct{}

var impl = &sdk.Implementation{Name: "test", Version: "0"}

func bind(
	t *testing.T, name func(protoreflect.MethodDescriptor) string, procedures ...string,
) (workspace *fake.Workspace, methods map[string]rpc.Method) {
	t.Helper()
	srv := connect.NewServer()
	workspace = &fake.Workspace{}
	testapiconnect.RegisterWorkspaceHandler(srv, workspace)
	workspace.OnRead = func(ctx context.Context, req *testapi.ReadRequest) (*testapi.ReadResponse, error) {
		owner, _ := ctx.Value(account{}).(string)
		return &testapi.ReadResponse{Content: "private", Offset: req.Offset, Owner: owner}, nil
	}
	methods, err := rpc.Bind(srv, name, procedures...)
	if err != nil {
		t.Fatal(err)
	}
	return workspace, methods
}

func byName(m protoreflect.MethodDescriptor) string { return strings.ToLower(string(m.Name())) }

func asOne(ctx context.Context, _ *sdk.CallToolRequest) context.Context {
	return context.WithValue(ctx, account{}, "one")
}

func noPanic(t *testing.T) recovery.Report {
	return func(_ context.Context, procedure string, value any, stack []byte) {
		t.Errorf("%s: %v\n%s", procedure, value, stack)
	}
}

func connected(t *testing.T, server *sdk.Server) *sdk.ClientSession {
	t.Helper()
	ours, theirs := sdk.NewInMemoryTransports()
	if _, err := server.Connect(t.Context(), ours, nil); err != nil {
		t.Fatal(err)
	}
	session, err := sdk.NewClient(impl, nil).Connect(t.Context(), theirs, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func call(t *testing.T, session *sdk.ClientSession, tool string, args any) (text string, ok bool) {
	t.Helper()
	res, err := session.CallTool(t.Context(), &sdk.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		return err.Error(), false
	}
	return res.Content[0].(*sdk.TextContent).Text, !res.IsError
}

func TestAddRefuses(t *testing.T) {
	good := mcp.Tool{Description: "Reads", Output: []string{"size"}, Session: asOne}
	with := func(change func(*mcp.Tool)) map[string]mcp.Tool {
		tool := good
		change(&tool)
		return map[string]mcp.Tool{"read": tool}
	}
	for name, tc := range map[string]struct {
		public string
		tools  map[string]mcp.Tool
		want   string
	}{
		"no tool for a method": {"read", nil, "read: a tool needs"},
		"no method for a tool": {"read", map[string]mcp.Tool{"read": good, "raed": good}, "the tool raed has no method"},
		"no description":       {"read", with(func(x *mcp.Tool) { x.Description = "" }), "needs a description"},
		"no output":            {"read", with(func(x *mcp.Tool) { x.Output = nil }), "needs a description"},
		"no session":           {"read", with(func(x *mcp.Tool) { x.Session = nil }), "needs a description"},
		"unknown output":       {"read", with(func(x *mcp.Tool) { x.Output = []string{"sise"} }), "no plain response field sise"},
		"a message in output":  {"read", with(func(x *mcp.Tool) { x.Output = []string{"detail"} }), "no plain response field detail"},
		"a name with a dot":    {"a.read", map[string]mcp.Tool{"a.read": good}, "a.read: not a name of a tool"},
		"a name that is a lie": {strings.Repeat("r", 65), map[string]mcp.Tool{strings.Repeat("r", 65): good}, "not a name of a tool"},
	} {
		t.Run(name, func(t *testing.T) {
			_, methods := bind(t, func(protoreflect.MethodDescriptor) string { return tc.public }, read)
			server := sdk.NewServer(impl, &sdk.ServerOptions{Capabilities: &sdk.ServerCapabilities{Tools: &sdk.ToolCapabilities{}}})
			if err := mcp.Add(server, methods, tc.tools, noPanic(t)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Add() = %v, want %q", err, tc.want)
			}
			list, err := connected(t, server).ListTools(t.Context(), nil)
			if err != nil || len(list.Tools) != 0 {
				t.Errorf("a refused Add left %d tools, %v", len(list.Tools), err)
			}
		})
	}
	if err := mcp.Add(sdk.NewServer(impl, nil), map[string]rpc.Method{"read": {}}, map[string]mcp.Tool{"read": good}, noPanic(t)); err == nil {
		t.Error("Add() took a method that is not bound")
	}
	_, methods := bind(t, byName, read)
	if err := mcp.Add(sdk.NewServer(impl, nil), methods, map[string]mcp.Tool{"read": good}, nil); err == nil {
		t.Error("Add() took no report of panics")
	}
}

// The list that was checked is the list that is used, or a later write to the
// caller's slice would let another field out.
func TestTheCheckedListIsKept(t *testing.T) {
	_, methods := bind(t, byName, read)
	server := sdk.NewServer(impl, nil)
	output := []string{"size"}
	tools := map[string]mcp.Tool{"read": {Description: "Reads", Output: output, Session: asOne}}
	if err := mcp.Add(server, methods, tools, noPanic(t)); err != nil {
		t.Fatal(err)
	}
	output[0] = "content"
	res, err := connected(t, server).CallTool(t.Context(), &sdk.CallToolParams{Name: "read"})
	if err != nil {
		t.Fatal(err)
	}
	structured, err := json.Marshal(res.StructuredContent)
	if text := res.Content[0].(*sdk.TextContent).Text; err != nil || text != `{"size":"0"}` || string(structured) != text {
		t.Errorf("content %s, structured %s, %v", text, structured, err)
	}
}

// Every shape is refused whose schema would promise calls that always fail.
func TestAddRefusesShapes(t *testing.T) {
	const (
		str      = descriptorpb.FieldDescriptorProto_TYPE_STRING
		optional = descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL
	)
	file, err := protodesc.NewFile(&descriptorpb.FileDescriptorProto{
		Name: new("shapes.proto"), Package: new("shapes"), Syntax: new("proto2"),
		Dependency: []string{
			"google/protobuf/wrappers.proto", "google/protobuf/timestamp.proto",
			"google/protobuf/empty.proto", "google/protobuf/descriptor.proto",
		},
		MessageType: []*descriptorpb.DescriptorProto{
			{Name: new("Plain"), Field: []*descriptorpb.FieldDescriptorProto{
				{Name: new("id"), Number: new(int32(1)), Label: new(optional), Type: new(str)},
			}},
			{Name: new("Required"), Field: []*descriptorpb.FieldDescriptorProto{
				{Name: new("id"), Number: new(int32(1)), Label: new(descriptorpb.FieldDescriptorProto_LABEL_REQUIRED), Type: new(str)},
			}},
			{Name: new("Times"), Field: []*descriptorpb.FieldDescriptorProto{
				{
					Name: new("at"), Number: new(int32(1)), Label: new(descriptorpb.FieldDescriptorProto_LABEL_REPEATED),
					Type: new(descriptorpb.FieldDescriptorProto_TYPE_MESSAGE), TypeName: new(".google.protobuf.Timestamp"),
				},
			}},
			{Name: new("Choice"), OneofDecl: []*descriptorpb.OneofDescriptorProto{{Name: new("one")}}, Field: []*descriptorpb.FieldDescriptorProto{
				{Name: new("id"), Number: new(int32(1)), Label: new(optional), Type: new(str), OneofIndex: new(int32(0))},
				{Name: new("path"), Number: new(int32(2)), Label: new(optional), Type: new(str), OneofIndex: new(int32(0))},
			}},
		},
		Service: []*descriptorpb.ServiceDescriptorProto{{Name: new("Service"), Method: []*descriptorpb.MethodDescriptorProto{
			{Name: new("Plain"), InputType: new(".shapes.Plain"), OutputType: new(".shapes.Plain")},
			{Name: new("Empty"), InputType: new(".google.protobuf.Empty"), OutputType: new(".shapes.Plain")},
			{Name: new("Required"), InputType: new(".shapes.Required"), OutputType: new(".shapes.Plain")},
			{Name: new("Choice"), InputType: new(".shapes.Choice"), OutputType: new(".shapes.Plain")},
			{Name: new("Wrapper"), InputType: new(".google.protobuf.StringValue"), OutputType: new(".shapes.Plain")},
			{Name: new("Time"), InputType: new(".google.protobuf.Timestamp"), OutputType: new(".shapes.Plain")},
			{Name: new("Answer"), InputType: new(".shapes.Plain"), OutputType: new(".google.protobuf.StringValue")},
			{Name: new("Times"), InputType: new(".shapes.Plain"), OutputType: new(".shapes.Times")},
			{Name: new("File"), InputType: new(".shapes.Plain"), OutputType: new(".google.protobuf.FileDescriptorProto")},
		}}},
	}, protoregistry.GlobalFiles)
	if err != nil {
		t.Fatal(err)
	}
	descriptors := file.Services().Get(0).Methods()
	for i := range descriptors.Len() {
		method := descriptors.Get(i)
		name, output := string(method.Name()), "id"
		switch name {
		case "Answer":
			output = "value"
		case "File":
			output = "name"
		case "Times":
			output = "at"
		}
		procedure := "/shapes.Service/" + name
		srv := connect.NewServer()
		srv.Register(connect.Method{Spec: connect.Spec{Procedure: procedure, Schema: method}})
		methods, err := rpc.Bind(srv, func(protoreflect.MethodDescriptor) string { return name }, procedure)
		if err != nil {
			t.Fatal(err)
		}
		tools := map[string]mcp.Tool{name: {Description: "x", Output: []string{output}, Session: asOne}}
		err = mcp.Add(sdk.NewServer(impl, nil), methods, tools, noPanic(t))
		if fine := name == "Plain" || name == "Empty" || name == "File"; fine != (err == nil) {
			t.Errorf("%s: Add() = %v", name, err)
		}
	}
}

// panicky is an error that panics when it is classified, outside the interceptors.
type panicky struct{}

func (panicky) Error() string { return "panicky" }
func (panicky) Unwrap() error { panic("classified") }

func TestPanicsOutsideTheInterceptors(t *testing.T) {
	for name, tc := range map[string]struct {
		session func(context.Context, *sdk.CallToolRequest) context.Context
		err     error
		value   string
	}{
		"in the session":        {func(context.Context, *sdk.CallToolRequest) context.Context { panic("session") }, nil, "session"},
		"in the classification": {asOne, panicky{}, "classified"},
	} {
		t.Run(name, func(t *testing.T) {
			workspace, methods := bind(t, byName, apply)
			workspace.OnApply = func(context.Context, *testapi.ApplyRequest) (*testapi.ApplyResponse, error) { return nil, tc.err }
			server := sdk.NewServer(impl, nil)
			var reported []string
			tool := mcp.Tool{Description: "x", Output: []string{"revision"}, Session: tc.session}
			err := mcp.Add(server, methods, map[string]mcp.Tool{"apply": tool},
				func(_ context.Context, procedure string, value any, _ []byte) {
					reported = append(reported, procedure+" "+value.(string))
					panic("the report itself")
				})
			if err != nil {
				t.Fatal(err)
			}
			text, ok := call(t, connected(t, server), "apply", nil)
			if ok || text != "internal error" || !slices.Equal(reported, []string{apply + " " + tc.value}) {
				t.Errorf("call = %q, %v, reported %q", text, ok, reported)
			}
		})
	}
}

// A tool with an empty request, whose caller is decided before the method runs.
func TestAccessIsDecidedBeforeTheMethod(t *testing.T) {
	denied := errx.New(errx.Forbidden, "access denied")
	access := func(next connect.ServerFunc) connect.ServerFunc {
		return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
			if ctx.Value(account{}) != "one" {
				return denied
			}
			return next(ctx, spec, stream)
		}
	}
	for name, tc := range map[string]struct {
		session func(context.Context, *sdk.CallToolRequest) context.Context
		args    any
		want    string
		ran     int64
	}{
		"allowed": {asOne, nil, `{"plan":"free"}`, 1},
		"another account": {func(ctx context.Context, _ *sdk.CallToolRequest) context.Context {
			return context.WithValue(ctx, account{}, "two")
		}, nil, "access denied", 0},
		"no account":               {func(ctx context.Context, _ *sdk.CallToolRequest) context.Context { return ctx }, nil, "access denied", 0},
		"account in the arguments": {asOne, map[string]any{"account": "two"}, "invalid arguments", 0},
	} {
		t.Run(name, func(t *testing.T) {
			accounts, sessions := &fake.Account{}, 0
			session := func(ctx context.Context, req *sdk.CallToolRequest) context.Context {
				sessions++
				return tc.session(ctx, req)
			}
			srv := connect.NewServer(access)
			testapiconnect.RegisterAccountHandler(srv, accounts)
			methods, err := rpc.Bind(srv, byName, testapiconnect.AccountShowProcedure)
			if err != nil {
				t.Fatal(err)
			}
			server := sdk.NewServer(impl, nil)
			tools := map[string]mcp.Tool{"show": {Description: "Shows the plan", Output: []string{"plan"}, Session: session}}
			if err := mcp.Add(server, methods, tools, noPanic(t)); err != nil {
				t.Fatal(err)
			}
			if text, _ := call(t, connected(t, server), "show", tc.args); text != tc.want || accounts.Calls.Load() != tc.ran {
				t.Errorf("call = %q, ran %d times", text, accounts.Calls.Load())
			}
			if sessions != 1 { // refused calls too, as the documentation of Session says
				t.Errorf("the session ran %d times", sessions)
			}
		})
	}
}

// The action took effect. A field that nobody offered must not turn that into an
// internal error.
func TestAnUnlistedFieldCannotFailTheCall(t *testing.T) {
	workspace, methods := bind(t, byName, read)
	workspace.OnRead = func(context.Context, *testapi.ReadRequest) (*testapi.ReadResponse, error) {
		return &testapi.ReadResponse{Content: "\xff", Size: 7}, nil
	}
	server := sdk.NewServer(impl, nil)
	tools := map[string]mcp.Tool{"read": {Description: "Reads", Output: []string{"size"}, Session: asOne}}
	if err := mcp.Add(server, methods, tools, noPanic(t)); err != nil {
		t.Fatal(err)
	}
	if text, ok := call(t, connected(t, server), "read", nil); !ok || text != `{"size":"7"}` {
		t.Errorf("call = %q, %v", text, ok)
	}
}

func TestATimeInTheOutput(t *testing.T) {
	for name, tc := range map[string]struct {
		until *timestamppb.Timestamp
		want  string
		ok    bool
	}{
		"set":     {timestamppb.New(time.Date(2026, 3, 1, 10, 0, 0, 5e8, time.UTC)), `{"size":"7","until":"2026-03-01T10:00:00.500Z"}`, true},
		"zero":    {&timestamppb.Timestamp{}, `{"size":"7","until":"1970-01-01T00:00:00Z"}`, true},
		"not set": {nil, `{"size":"7"}`, true},
		"invalid": {&timestamppb.Timestamp{Nanos: -1}, "internal error", false},
	} {
		t.Run(name, func(t *testing.T) {
			workspace, methods := bind(t, byName, read)
			workspace.OnRead = func(context.Context, *testapi.ReadRequest) (*testapi.ReadResponse, error) {
				return &testapi.ReadResponse{Content: "private", Size: 7, Until: tc.until}, nil
			}
			server := sdk.NewServer(impl, nil)
			tools := map[string]mcp.Tool{"read": {Description: "Reads", Output: []string{"size", "until"}, Session: asOne}}
			if err := mcp.Add(server, methods, tools, noPanic(t)); err != nil {
				t.Fatal(err)
			}
			res, err := connected(t, server).CallTool(t.Context(), &sdk.CallToolParams{Name: "read"})
			if err != nil {
				t.Fatal(err)
			}
			if text := res.Content[0].(*sdk.TextContent).Text; res.IsError == tc.ok || text != tc.want {
				t.Errorf("call = %q, error %v", text, res.IsError)
			}
			structured, err := json.Marshal(res.StructuredContent)
			if want := map[bool]string{true: tc.want, false: "null"}[tc.ok]; err != nil || string(structured) != want {
				t.Errorf("structured %s, %v", structured, err)
			}
		})
	}
}

// What the schema of an integer allows, CallJSON takes, and the other way round.
func TestIntegerSchemas(t *testing.T) {
	workspace, methods := bind(t, byName, read)
	server := sdk.NewServer(impl, nil)
	tools := map[string]mcp.Tool{"read": {Description: "Reads", Output: []string{"size"}, Session: asOne}}
	if err := mcp.Add(server, methods, tools, noPanic(t)); err != nil {
		t.Fatal(err)
	}
	session := connected(t, server)
	list, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(list.Tools[0].InputSchema)
	if err != nil {
		t.Fatal(err)
	}
	var schema jsonschema.Schema
	if err = json.Unmarshal(data, &schema); err != nil {
		t.Fatal(err)
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	for args, want := range map[string]bool{
		`{"depth":2147483647}`: true, `{"depth":2147483648}`: false, `{"depth":-2147483648}`: true, `{"depth":-2147483649}`: false,
		`{"length":4294967295}`: true, `{"length":4294967296}`: false, `{"length":-1}`: false,
		`{"offset":"18446744073709551615"}`: true, `{"offset":"-1"}`: false, `{"offset":"01"}`: false, `{"offset":"0"}`: true,
		`{"since":"-9223372036854775808"}`: true, `{"since":"9223372036854775807"}`: true, `{"since":"-01"}`: false,
	} {
		var value map[string]any
		if err := json.Unmarshal([]byte(args), &value); err != nil {
			t.Fatal(err)
		}
		valid := resolved.Validate(value) == nil
		workspace.Calls.Store(0)
		_, taken := call(t, session, "read", json.RawMessage(args))
		if valid != want || taken != want || (workspace.Calls.Load() == 1) != want {
			t.Errorf("%s: schema %v, call %v, want %v", args, valid, taken, want)
		}
	}
}

func TestTools(t *testing.T) {
	workspace, methods := bind(t, byName, read, apply, search)
	server := sdk.NewServer(impl, nil)
	err := mcp.Add(server, methods, map[string]mcp.Tool{
		"read":   {Description: "Reads", Output: []string{"size", "offset", "owner"}, Session: asOne},
		"apply":  {Description: "Applies", Output: []string{"revision"}, Session: asOne},
		"search": {Description: "Searches", Output: []string{"size"}, Session: asOne},
	}, noPanic(t))
	if err != nil {
		t.Fatal(err)
	}
	session := connected(t, server)

	list, err := session.ListTools(t.Context(), nil)
	if err != nil || len(list.Tools) != 3 {
		t.Fatalf("ListTools() = %v, %v", list, err)
	}
	for _, tool := range list.Tools {
		if tool.Annotations == nil || tool.Annotations.ReadOnlyHint != (tool.Name == "read") {
			t.Errorf("%s: annotations %+v", tool.Name, tool.Annotations)
		}
		schema, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]string{
			"read": `{"additionalProperties":false,"properties":{"depth":{"maximum":2147483647,"minimum":-2147483648,"type":"integer"},` +
				`"hidden":{"type":"boolean"},` +
				`"length":{"maximum":4294967295,"minimum":0,"type":"integer"},"mode":{"enum":["MODE_UNSPECIFIED","MODE_FAST"],"type":"string"},` +
				`"offset":{"pattern":"^(0|[1-9][0-9]{0,19})$","type":"string"},"since":{"pattern":"^(0|-?[1-9][0-9]{0,18})$","type":"string"},` +
				`"workspaceId":{"type":"string"}},"type":"object"}`,
			"apply":  `{"additionalProperties":false,"properties":{"change":{"type":"string"}},"type":"object"}`,
			"search": `{"additionalProperties":false,"properties":{"words":{"items":{"type":"string"},"type":"array"}},"type":"object"}`,
		}[tool.Name]
		if string(schema) != want {
			t.Errorf("%s: schema %s", tool.Name, schema)
		}
	}

	private := errors.New("password=1")
	for name, tc := range map[string]struct {
		tool string
		args any
		err  error // of apply
		want string
		ok   bool
		ran  int64
	}{
		"only listed fields":  {"read", map[string]any{"offset": "0"}, nil, `{"offset":"0","owner":"one","size":"0"}`, true, 1},
		"no arguments":        {"read", nil, nil, `{"owner":"one","size":"0"}`, true, 1},
		"a list":              {"search", map[string]any{"words": []string{"a"}}, nil, `{"size":"0"}`, true, 1},
		"an extra argument":   {"read", map[string]any{"account": "two"}, nil, "invalid arguments", false, 0},
		"a wrong type":        {"read", map[string]any{"hidden": "yes"}, nil, "invalid arguments", false, 0},
		"a classified error":  {"apply", nil, errx.New(errx.Forbidden, "access denied").Cause(private), "access denied", false, 1},
		"an unexpected error": {"apply", nil, private, "internal error", false, 1},
	} {
		t.Run(name, func(t *testing.T) {
			workspace.Calls.Store(0)
			workspace.OnApply = func(context.Context, *testapi.ApplyRequest) (*testapi.ApplyResponse, error) { return nil, tc.err }
			text, ok := call(t, session, tc.tool, tc.args)
			if text != tc.want || ok != tc.ok || workspace.Calls.Load() != tc.ran {
				t.Errorf("call = %q, %v, ran %d times", text, ok, workspace.Calls.Load())
			}
		})
	}
}

// Over HTTP the caller is the one the token names. Two accounts call at once, and a
// token that was revoked stops at once.
func TestToolsOverHTTP(t *testing.T) {
	workspace, methods := bind(t, byName, read)
	server := sdk.NewServer(impl, nil)
	err := mcp.Add(server, methods, map[string]mcp.Tool{"read": {Description: "Reads", Output: []string{"owner"},
		Session: func(ctx context.Context, req *sdk.CallToolRequest) context.Context {
			return context.WithValue(ctx, account{}, req.Extra.TokenInfo.UserID)
		}}}, noPanic(t))
	if err != nil {
		t.Fatal(err)
	}
	var revoked sync.Map
	verify := func(_ context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
		if _, gone := revoked.Load(token); gone || token == "" {
			return nil, auth.ErrInvalidToken
		}
		return &auth.TokenInfo{UserID: "owner of " + token, Expiration: time.Now().Add(time.Hour)}, nil
	}
	handler := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return server }, &sdk.StreamableHTTPOptions{Stateless: true})
	ts := httptest.NewServer(auth.RequireBearerToken(verify, nil)(handler))
	t.Cleanup(ts.Close)
	dial := func(token string) (*sdk.ClientSession, error) {
		return sdk.NewClient(impl, nil).Connect(t.Context(), &sdk.StreamableClientTransport{
			Endpoint: ts.URL, MaxRetries: -1, DisableStandaloneSSE: true, HTTPClient: &http.Client{Transport: bearer(token)},
		}, nil)
	}

	if _, err := dial(""); err == nil {
		t.Error("a client without a token connected")
	}
	sessions := map[string]*sdk.ClientSession{}
	for _, token := range []string{"a", "b"} {
		session, err := dial(token)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = session.Close() })
		sessions[token] = session
	}
	var wg sync.WaitGroup
	for token, session := range sessions {
		for range 10 {
			wg.Go(func() {
				if text, ok := call(t, session, "read", nil); !ok || text != `{"owner":"owner of `+token+`"}` {
					t.Errorf("%s got %s", token, text)
				}
			})
		}
	}
	wg.Wait()

	rawCalls(t, ts.URL)

	ran := workspace.Calls.Load()
	revoked.Store("b", true)
	if text, ok := call(t, sessions["b"], "read", nil); ok || workspace.Calls.Load() != ran {
		t.Errorf("after the token was revoked: %s", text)
	}
}

// The SDK's client always sends arguments. Others leave them out or send null.
func rawCalls(t *testing.T, url string) {
	t.Helper()
	for _, params := range []string{`{"name":"read"}`, `{"name":"read","arguments":null}`} {
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":` + params + `}`
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		res, err := (&http.Client{Transport: bearer("a")}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		answer, err := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if err != nil || !strings.Contains(string(answer), `"structuredContent":{"owner":"owner of a"}`) {
			t.Errorf("%s: %s, %v", params, answer, err)
		}
	}
}

type bearer string

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(r)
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

func TestTheContractClosesATool(t *testing.T) {
	ledger := &fake.Ledger{}
	methods := bound(t, ledger, "z_post", testapiconnect.LedgerPostProcedure)
	_, open := bind(t, byName, read) // it has no option, and comes first
	methods["read"] = open["read"]
	server := sdk.NewServer(impl, &sdk.ServerOptions{Capabilities: &sdk.ServerCapabilities{Tools: &sdk.ToolCapabilities{}}})
	err := mcp.Add(server, methods, map[string]mcp.Tool{
		"z_post": {Description: "Posts", Output: []string{"amount"}, Session: asOne},
		"read":   {Description: "Reads", Output: []string{"size"}, Session: asOne},
	}, noPanic(t))
	if err == nil || !strings.Contains(err.Error(), "the contract of /netgex.testapi.v1.Ledger/Post does not list TRANSPORT_MCP") {
		t.Errorf("Add() = %v", err)
	}
	session := connected(t, server)
	if list, err := session.ListTools(t.Context(), nil); err != nil || len(list.Tools) != 0 {
		t.Errorf("a refused Add left %d tools, %v", len(list.Tools), err)
	}
	if _, ok := call(t, session, "z_post", map[string]any{}); ok || ledger.Posts.Load() != 0 {
		t.Error("the method ran")
	}
}
