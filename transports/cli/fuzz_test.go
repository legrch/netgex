package cli_test

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/legrch/netgex/internal/testkit/testapi"
	"github.com/legrch/netgex/transports/cli"
)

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
