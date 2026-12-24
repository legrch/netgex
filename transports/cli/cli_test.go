package cli_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/legrch/netgex/errx"
	"github.com/legrch/netgex/internal/testkit/testapi"
	"github.com/legrch/netgex/internal/testkit/testapi/fake"
	"github.com/legrch/netgex/internal/testkit/testapi/testapiconnect"
	"github.com/legrch/netgex/rpc"
	"github.com/legrch/netgex/transports/cli"
)

var procedures = map[string]string{
	"Read":   testapiconnect.WorkspaceReadProcedure,
	"Apply":  testapiconnect.WorkspaceApplyProcedure,
	"Search": testapiconnect.WorkspaceSearchProcedure,
}

// bind gives methods, by their names in the contract, the names of commands.
func bind(t *testing.T, names map[string]string) (workspace *fake.Workspace, methods map[string]rpc.Method) {
	t.Helper()
	srv := connect.NewServer()
	workspace = &fake.Workspace{}
	testapiconnect.RegisterWorkspaceHandler(srv, workspace)
	var open []string
	for method := range names {
		open = append(open, procedures[method])
	}
	methods, err := rpc.Bind(srv, func(m protoreflect.MethodDescriptor) string { return names[string(m.Name())] }, open...)
	if err != nil {
		t.Fatal(err)
	}
	return workspace, methods
}

func commands(t *testing.T, names map[string]string) (workspace *fake.Workspace, c *cli.Commands) {
	t.Helper()
	workspace, methods := bind(t, names)
	c, err := cli.New(methods)
	if err != nil {
		t.Fatal(err)
	}
	return workspace, c
}

func TestNewRefuses(t *testing.T) {
	for name, tc := range map[string]struct{ method, command, want string }{
		"a list":             {"Search", "search", "netgex.testapi.v1.SearchRequest.words cannot be a flag"},
		"a blank name":       {"Read", " ", "not a command name"},
		"uneven spaces":      {"Read", "plan  show", "not a command name"},
		"a name like a flag": {"Read", "-read", "not a command name"},
		"a word like a flag": {"Read", "plan --show", "not a command name"},
	} {
		t.Run(name, func(t *testing.T) {
			_, methods := bind(t, map[string]string{tc.method: tc.command})
			if c, err := cli.New(methods); err == nil || !strings.Contains(err.Error(), tc.want) || c != nil {
				t.Errorf("New() = %v, want %q", err, tc.want)
			}
		})
	}
	optional, required := descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, descriptorpb.FieldDescriptorProto_LABEL_REQUIRED
	for field, label := range map[string]descriptorpb.FieldDescriptorProto_Label{
		"_id": optional, "h": optional, "help": optional, "id": required,
	} {
		if _, err := cli.New(methodWithField(t, field, label)); err == nil || !strings.Contains(err.Error(), "test.Request."+field) {
			t.Errorf("New() took the field %s: %v", field, err)
		}
	}
	if _, err := cli.New(methodWithField(t, "id", optional)); err != nil {
		t.Error(err)
	}
	if _, err := cli.New(map[string]rpc.Method{"read": {}}); err == nil {
		t.Error("New() took a method that is not bound")
	}
}

// methodWithField binds a method whose request has one bool field, in proto2.
func methodWithField(t *testing.T, field string, label descriptorpb.FieldDescriptorProto_Label) map[string]rpc.Method {
	t.Helper()
	file, err := protodesc.NewFile(&descriptorpb.FileDescriptorProto{
		Name: new("test.proto"), Package: new("test"), Syntax: new("proto2"),
		MessageType: []*descriptorpb.DescriptorProto{{Name: new("Request"), Field: []*descriptorpb.FieldDescriptorProto{{
			Name: new(field), Number: new(int32(1)), Label: new(label), Type: new(descriptorpb.FieldDescriptorProto_TYPE_BOOL),
		}}}},
		Service: []*descriptorpb.ServiceDescriptorProto{{Name: new("Service"), Method: []*descriptorpb.MethodDescriptorProto{{
			Name: new("Do"), InputType: new(".test.Request"), OutputType: new(".test.Request"),
		}}}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := connect.NewServer()
	srv.Register(connect.Method{Spec: connect.Spec{Procedure: "/test.Service/Do", Schema: file.Services().Get(0).Methods().Get(0)}})
	methods, err := rpc.Bind(srv, func(protoreflect.MethodDescriptor) string { return "do" }, "/test.Service/Do")
	if err != nil {
		t.Fatal(err)
	}
	return methods
}

func TestRun(t *testing.T) {
	workspace, c := commands(t, map[string]string{"Read": "plan show", "Apply": "plan"})
	var got *testapi.ReadRequest
	workspace.OnRead = func(_ context.Context, req *testapi.ReadRequest) (*testapi.ReadResponse, error) {
		got = req
		return &testapi.ReadResponse{Content: "<a> b", Offset: req.Offset}, nil
	}
	const usage, unknown = "Usage of plan show", "unknown command"
	for name, tc := range map[string]struct {
		args           string
		code           int
		stdout, stderr string // stderr is a part of the text
		calls          int64
		want           *testapi.ReadRequest
	}{
		"every kind of flag": {
			"plan show --workspace-id w1 --offset 0 --length 4294967295 --since -9 --depth=-2 --hidden --mode MODE_FAST", cli.OK,
			`{"content":"<a> b","size":"0","offset":"0","owner":""}` + "\n", "", 1,
			&testapi.ReadRequest{
				WorkspaceId: "w1", Offset: new(uint64(0)), Length: 4294967295, Since: -9, Depth: -2, Hidden: true, Mode: testapi.Mode_MODE_FAST,
			},
		},
		"no flags":           {"plan show", cli.OK, `{"content":"<a> b","size":"0","owner":""}` + "\n", "", 1, &testapi.ReadRequest{}},
		"shorter name":       {"plan", cli.OK, `{"revision":"1"}` + "\n", "", 1, nil},
		"help":               {"plan show --help", cli.OK, "", usage, 0, nil},
		"nothing":            {"", cli.Usage, "", "  plan\n  plan show\n", 0, nil},
		"unknown command":    {"plans show", cli.Usage, "", unknown, 0, nil},
		"unknown flag":       {"plan show --account other", cli.Usage, "", "-account", 0, nil},
		"unexpected word":    {"plan show w1", cli.Usage, "", `unexpected argument "w1"`, 0, nil},
		"word for short":     {"plan shows", cli.Usage, "", `unexpected argument "shows"`, 0, nil},
		"number too big":     {"plan show --length 4294967296", cli.Usage, "", "out of range", 0, nil},
		"negative number":    {"plan show --offset -1", cli.Usage, "", "invalid", 0, nil},
		"not a mode":         {"plan show --mode SLOW", cli.Usage, "", "not a value of Mode", 0, nil},
		"not UTF-8":          {"plan show --workspace-id \xff", cli.Usage, "", "not valid UTF-8", 0, nil},
		"flag without value": {"plan show --mode", cli.Usage, "", "needs an argument", 0, nil},
	} {
		t.Run(name, func(t *testing.T) {
			got = nil
			workspace.Calls.Store(0)
			var stdout, stderr bytes.Buffer
			code := c.Run(t.Context(), strings.Fields(tc.args), &stdout, &stderr)
			if code != tc.code || stdout.String() != tc.stdout || workspace.Calls.Load() != tc.calls {
				t.Errorf("Run() = %d, stdout %q, stderr %q, calls %d", code, &stdout, &stderr, workspace.Calls.Load())
			}
			if !strings.Contains(stderr.String(), tc.stderr) || (tc.stderr == "" && stderr.Len() > 0) {
				t.Errorf("stderr %q, want %q", &stderr, tc.stderr)
			}
			if tc.want != nil && !proto.Equal(got, tc.want) {
				t.Errorf("request %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRunShowsOnlyPublicText(t *testing.T) {
	workspace, c := commands(t, map[string]string{"Apply": "apply"})
	busy := errx.Define(errx.Unavailable, "test", "busy", "queue is busy")
	secret := errors.New("password=1")
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"classified": {busy.Cause(secret), "error: queue is busy\n"},
		"plain":      {secret, "error: internal error\n"},
		"joined":     {errors.Join(busy, secret), "error: internal error\n"},
	} {
		t.Run(name, func(t *testing.T) {
			workspace.OnApply = func(context.Context, *testapi.ApplyRequest) (*testapi.ApplyResponse, error) {
				return nil, tc.err
			}
			var stdout, stderr bytes.Buffer
			code := c.Run(t.Context(), []string{"apply"}, &stdout, &stderr)
			if code != cli.Failed || stdout.Len() > 0 || stderr.String() != tc.want {
				t.Errorf("Run() = %d, stdout %q, stderr %q", code, &stdout, &stderr)
			}
		})
	}
}

type closedPipe struct{}

func (closedPipe) Write([]byte) (int, error) { return 0, errors.New("closed") }

// The effect happened and the answer was lost: say so, and do not claim success.
func TestRunReportsALostResult(t *testing.T) {
	workspace, c := commands(t, map[string]string{"Apply": "apply"})
	var stderr bytes.Buffer
	code := c.Run(t.Context(), []string{"apply"}, closedPipe{}, &stderr)
	if code != cli.Failed || !strings.Contains(stderr.String(), "succeeded, but its result was not written") || workspace.Calls.Load() != 1 {
		t.Errorf("Run() = %d, stderr %q, calls %d", code, &stderr, workspace.Calls.Load())
	}
}

// shortWriter takes a part of a line and, against the contract of io.Writer, no error.
type shortWriter struct{ writes int }

func (w *shortWriter) Write(line []byte) (int, error) {
	w.writes++
	return len(line) - 1, nil
}

// A cut answer is a lost one, and neither the method nor the write is repeated.
func TestRunReportsAShortWrite(t *testing.T) {
	workspace, c := commands(t, map[string]string{"Apply": "apply"})
	var stdout shortWriter
	var stderr bytes.Buffer
	code := c.Run(t.Context(), []string{"apply"}, &stdout, &stderr)
	if code != cli.Failed || stderr.String() != "error: the command succeeded, but its result was not written\n" {
		t.Errorf("Run() = %d, stderr %q", code, &stderr)
	}
	if workspace.Calls.Load() != 1 || stdout.writes != 1 {
		t.Errorf("the method ran %d times, stdout was written %d times", workspace.Calls.Load(), stdout.writes)
	}
}

// Any command line either runs the method once and prints one line of JSON, or
// asks for help or is wrong and never reaches the method.
func FuzzRun(f *testing.F) {
	for _, args := range []string{
		"read\n--workspace-id\nw1\n--offset=0\n--length\n1\n--since\n-1\n--depth\n-1\n--hidden\n--mode\nMODE_FAST",
		"read", "", "raed", "read\n--help", "read\n--", "read\n--length\n-1", "read\n--length\n4294967296", "read\nextra",
		"read\n--mode\nFAST", "read\n--hidden=maybe", "read\n--workspace-id", "read\n--workspace-id\n\xff", "read\n--workspace-id\n--hidden",
	} {
		f.Add(args)
	}
	f.Fuzz(func(t *testing.T, line string) {
		workspace, c := commands(t, map[string]string{"Read": "read"})
		workspace.OnRead = func(_ context.Context, req *testapi.ReadRequest) (*testapi.ReadResponse, error) {
			if _, err := proto.Marshal(req); err != nil {
				t.Errorf("the method got a request that cannot be sent: %v", err)
			}
			return &testapi.ReadResponse{Content: req.GetWorkspaceId()}, nil
		}
		var stdout, stderr bytes.Buffer
		code := c.Run(t.Context(), strings.Split(line, "\n"), &stdout, &stderr)
		switch calls := workspace.Calls.Load(); {
		case calls == 1:
			out, ended := strings.CutSuffix(stdout.String(), "\n")
			err := protojson.Unmarshal([]byte(out), &testapi.ReadResponse{})
			if code != cli.OK || !ended || strings.Contains(out, "\n") || err != nil || stderr.Len() != 0 {
				t.Errorf("Run(%q) = %d, stdout %q, stderr %q, %v", line, code, &stdout, &stderr, err)
			}
		case calls != 0 || code == cli.Failed || stdout.Len() != 0 || stderr.Len() == 0:
			t.Errorf("Run(%q) = %d, the method ran %d times, stdout %q, stderr %q", line, code, calls, &stdout, &stderr)
		}
	})
}
