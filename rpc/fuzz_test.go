package rpc_test

import (
	"context"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/legrch/netgex/internal/testkit/testapi"
	"github.com/legrch/netgex/rpc"
)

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
