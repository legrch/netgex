// Package schedule runs the methods of a connect.Server as jobs of a scheduler.
package schedule

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/legrch/netgex/internal/contract"
	rpcv1 "github.com/legrch/netgex/proto/netgex/rpc/v1"
	"github.com/legrch/netgex/rpc"
	"github.com/legrch/netgex/scheduler"
)

// Protocol is what interceptors find in connect.CallInfo.Protocol of a scheduled call.
const Protocol = "schedule"

// Func returns the function of a scheduler.Job that calls method with request on
// every run, through the interceptors of its server. Every run gets its own copy
// of request as it is now. The context of a run ends with the timeout of the job
// and with the scheduler.
//
// Nobody is behind the call: it has no headers, no address and no session. An
// interceptor that checks access recognizes it by Protocol and decides which
// methods the schedule may call.
//
// The run is over, and the lock of the job is released, when the call returns. An
// interceptor that gives up on a method and returns first leaves it running, and the
// next run may overlap it: see rpc.Method.Call. Use interceptors that wait, such as
// interceptors/deadline, or make the method safe to overlap.
//
// The error of the method comes back to the scheduler as it is, which logs it with
// its private text. The response is dropped: a method that has something to record
// records it itself. Func fails when method is not bound, when its option
// netgex.rpc.v1.method does not list SCHEDULE, and when request is not a request of it;
// treat that as fatal.
func Func(method rpc.Method, request proto.Message) (scheduler.JobFunc, error) {
	desc := method.Descriptor()
	if desc == nil {
		return nil, errors.New("schedule: the method is not bound")
	}
	if err := contract.CheckTransport(desc, rpcv1.Transport_TRANSPORT_SCHEDULE); err != nil {
		return nil, fmt.Errorf("schedule: %w", err)
	}
	if request == nil || !request.ProtoReflect().IsValid() {
		return nil, fmt.Errorf("schedule: %s has no request", desc.FullName())
	}
	if got, want := request.ProtoReflect().Descriptor().FullName(), desc.Input().FullName(); got != want {
		return nil, fmt.Errorf("schedule: %s takes %s, not %s", desc.FullName(), want, got)
	}
	body, err := proto.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("schedule: the request of %s: %w", desc.FullName(), err)
	}
	return func(ctx context.Context) (any, error) {
		_, err := method.Call(ctx, &connect.CallInfo{Protocol: Protocol}, func(req proto.Message) error {
			return proto.Unmarshal(body, req)
		})
		return nil, err
	}, nil
}
