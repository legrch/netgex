package cli_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/legrch/netgex/errx"
	"github.com/legrch/netgex/internal/testapi"
	"github.com/legrch/netgex/internal/testapi/fake"
	"github.com/legrch/netgex/internal/testapi/testapiconnect"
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
	if _, err := cli.New(map[string]rpc.Method{"read": {}}); err == nil {
		t.Error("New() took a method that is not bound")
	}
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
			`{"content":"<a> b","size":"0","offset":"0"}` + "\n", "", 1,
			&testapi.ReadRequest{
				WorkspaceId: "w1", Offset: new(uint64(0)), Length: 4294967295, Since: -9, Depth: -2, Hidden: true, Mode: testapi.Mode_MODE_FAST,
			},
		},
		"no flags":           {"plan show", cli.OK, `{"content":"<a> b","size":"0"}` + "\n", "", 1, &testapi.ReadRequest{}},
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
