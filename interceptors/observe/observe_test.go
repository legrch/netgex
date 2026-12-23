package observe_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/legrch/netgex/interceptors/observe"
)

func TestNew(t *testing.T) {
	failed := errors.New("failed")
	for name, want := range map[string]error{"success": nil, "failure": failed} {
		t.Run(name, func(t *testing.T) {
			var calls []observe.Call
			srv := connect.NewServer(observe.New(func(_ context.Context, call observe.Call) {
				if call.Duration < 0 {
					t.Errorf("duration %s", call.Duration)
				}
				call.Duration = 0
				calls = append(calls, call)
			}))
			srv.Register(connect.Method{Spec: connect.Spec{Procedure: "/x/Y"}, Handler: func(
				context.Context, connect.Spec, connect.ServerStream,
			) error {
				return want
			}})

			err := srv.Call(t.Context(), "/x/Y", &connect.CallInfo{Protocol: "test"}, nil)

			if !errors.Is(err, want) {
				t.Errorf("err = %v, want %v", err, want)
			}
			if one := []observe.Call{{Procedure: "/x/Y", Protocol: "test", Err: want}}; !reflect.DeepEqual(calls, one) {
				t.Errorf("observed %+v", calls)
			}
		})
	}
}

func TestAReportIsRequired(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("New(nil) did not panic")
		}
	}()
	observe.New(nil)
}
