//go:build darwin || linux

package socket_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/legrch/netgex/internal/testkit/testapi"
	"github.com/legrch/netgex/internal/testkit/testapi/testapiconnect"
	"github.com/legrch/netgex/rpc"
	"github.com/legrch/netgex/transports/socket"
	"github.com/legrch/netgex/transports/stream"
)

type orders struct {
	testapiconnect.UnimplementedOrdersHandler
}

func (orders) Describe(_ context.Context, req *testapi.OrderRequest) (*testapi.OrderResponse, error) {
	return &testapi.OrderResponse{Title: "tea for " + req.GetId()}, nil
}

// A program serves a socket in a new directory, and another one calls it.
func Example() {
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

	// A new directory at each start: a crash leaves nothing in the way
	dir, err := os.MkdirTemp("/tmp", "orders") // short: the system limits the path of a socket
	if err != nil {
		panic(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	path := filepath.Join(dir, "socket")
	listener, err := socket.Listen(path)
	if err != nil {
		panic(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	served := make(chan error)
	go func() { served <- listener.Serve(ctx, server) }()

	// The caller, another process of the same user
	conn, err := socket.Dial(ctx, path)
	if err != nil {
		panic(err)
	}
	client, err := stream.NewClient(ctx, conn, conn, "1.0.0")
	if err != nil {
		panic(err)
	}
	order := &testapi.OrderResponse{}
	err = client.Call(ctx, "describe", &testapi.OrderRequest{Id: "a1"}, order)
	fmt.Println(order.GetTitle(), err)
	_ = client.Close()

	stop()
	fmt.Println(<-served)
	// Output:
	// tea for a1 <nil>
	// <nil>
}
