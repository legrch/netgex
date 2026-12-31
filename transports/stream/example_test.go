package stream_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/legrch/netgex/internal/testkit/testapi"
	"github.com/legrch/netgex/internal/testkit/testapi/testapiconnect"
	"github.com/legrch/netgex/rpc"
	"github.com/legrch/netgex/transports/stream"
)

type orders struct {
	testapiconnect.UnimplementedOrdersHandler
}

func (orders) Describe(_ context.Context, req *testapi.OrderRequest) (*testapi.OrderResponse, error) {
	return &testapi.OrderResponse{Title: "tea for " + req.GetId()}, nil
}

// A program serves its stdin and stdout, and here a pipe stands for them.
func ExampleServer_Serve() {
	srv := connect.NewServer() // the interceptors of the application go here
	testapiconnect.RegisterOrdersHandler(srv, orders{})
	name := func(m protoreflect.MethodDescriptor) string { return strings.ToLower(string(m.Name())) }
	methods, err := rpc.Bind(srv, name, testapiconnect.OrdersDescribeProcedure)
	if err != nil {
		panic(err)
	}
	server, err := stream.New(methods, "1.0.0")
	if err != nil {
		panic(err)
	}

	stdin, toProgram := io.Pipe()
	fromProgram, stdout := io.Pipe()
	ctx := context.Background()
	served := make(chan error)
	go func() { served <- server.Serve(ctx, stdin, stdout) }() // os.Stdin and os.Stdout in the program

	client, err := stream.NewClient(ctx, fromProgram, toProgram, "1.0.0")
	if err != nil {
		panic(err)
	}
	order := &testapi.OrderResponse{}
	err = client.Call(ctx, "describe", &testapi.OrderRequest{Id: "a1"}, order)
	fmt.Println(order.GetTitle(), err)

	err = client.Call(ctx, "place", &testapi.OrderRequest{Id: "a1"}, order)
	fmt.Println(errors.Is(err, stream.ErrNotStarted), connect.CodeOf(err))

	_ = client.Close() // the end of the stream ends Serve
	fmt.Println(<-served)
	// Output:
	// tea for a1 <nil>
	// true unimplemented
	// <nil>
}
