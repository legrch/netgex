// Package command_test puts the methods of a connect.Server in the table of a program.
package command_test

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/legrch/netgex/command"
	"github.com/legrch/netgex/internal/testkit/testapi/fake"
	"github.com/legrch/netgex/internal/testkit/testapi/testapiconnect"
	"github.com/legrch/netgex/rpc"
	"github.com/legrch/netgex/transports/cli"
)

type output struct{ bytes.Buffer }

func (*output) Close() error { return nil }

// The exit codes of the program, of its own command and of cli.Run stay apart, and
// the methods are built only for a command that needs them.
func TestMethodsInATable(t *testing.T) {
	const usage = 2
	workspace, builds := &fake.Workspace{}, 0
	methods := func() *cli.Commands {
		builds++
		srv := connect.NewServer()
		testapiconnect.RegisterWorkspaceHandler(srv, workspace)
		bound, err := rpc.Bind(srv, func(m protoreflect.MethodDescriptor) string {
			return "workspace " + strings.ToLower(string(m.Name()))
		}, testapiconnect.WorkspaceReadProcedure)
		if err != nil {
			t.Fatal(err)
		}
		commands, err := cli.New(bound)
		if err != nil {
			t.Fatal(err)
		}
		return commands
	}
	table, err := command.New(
		command.Command{Name: "check", Run: func([]string, io.ReadCloser, io.WriteCloser, io.Writer) int { return 78 }},
		command.Command{Name: "workspace", Run: func(args []string, _ io.ReadCloser, out io.WriteCloser, diagnostics io.Writer) int {
			return methods().Run(t.Context(), append([]string{"workspace"}, args...), out, diagnostics)
		}},
	)
	if err != nil {
		t.Fatal(err)
	}
	for line, want := range map[string]struct {
		code, builds int
		calls        int64
	}{
		"other":                            {usage, 0, 0},
		"check":                            {78, 0, 0},
		"workspace read --workspace-id w1": {cli.OK, 1, 1},
		"workspace read --unknown":         {cli.Usage, 1, 0},
		"workspace remove":                 {cli.Usage, 1, 0},
	} {
		t.Run(line, func(t *testing.T) {
			var out output
			var diagnostics bytes.Buffer
			builds = 0
			workspace.Calls.Store(0)
			code, found := table.Dispatch(strings.Fields(line), nil, &out, &diagnostics)
			if !found {
				code = usage
			}
			if code != want.code || builds != want.builds || workspace.Calls.Load() != want.calls || (out.Len() > 0) != (code == cli.OK) {
				t.Errorf("exit %d, built %d times, ran %d times, stdout %q, diagnostics %q",
					code, builds, workspace.Calls.Load(), &out.Buffer, &diagnostics)
			}
		})
	}
}
