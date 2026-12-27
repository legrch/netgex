package inproc_test

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect/v2"

	"github.com/legrch/netgex/internal/testkit/testapi"
	"github.com/legrch/netgex/internal/testkit/testapi/testapiconnect"
	rpcv1 "github.com/legrch/netgex/proto/netgex/rpc/v1"
	"github.com/legrch/netgex/rpc"
	"github.com/legrch/netgex/transports/inproc"
)

// tx stands for a database transaction, which the application keeps in the context.
type tx struct{ writes []string }

type txInContext struct{}

func current(ctx context.Context) (*tx, error) {
	if open, ok := ctx.Value(txInContext{}).(*tx); ok {
		return open, nil
	}
	return nil, errors.New("no open transaction")
}

func write(ctx context.Context, what string) error {
	open, err := current(ctx)
	if err == nil {
		open.writes = append(open.writes, what)
	}
	return err
}

// books is the module that owns the ledger. It asks the orders what it posts.
type books struct {
	testapiconnect.UnimplementedLedgerHandler
	orders testapiconnect.OrdersClient
}

func (b books) Post(ctx context.Context, req *testapi.PostRequest) (*testapi.BalanceResponse, error) {
	order, err := b.orders.Describe(ctx, &testapi.OrderRequest{Id: req.GetAccount()})
	if err != nil {
		return nil, err
	}
	return &testapi.BalanceResponse{Amount: req.GetAmount()}, write(ctx, "post "+order.GetTitle())
}

// shop is the module that owns the orders. Both know the contract of the other and not
// the module.
type shop struct{ ledger testapiconnect.LedgerClient }

func (s shop) Place(ctx context.Context, req *testapi.OrderRequest) (*testapi.OrderResponse, error) {
	if err := write(ctx, "order "+req.GetId()); err != nil {
		return nil, err
	}
	_, err := s.ledger.Post(ctx, &testapi.PostRequest{Account: req.GetId(), Amount: 100})
	return &testapi.OrderResponse{}, err
}

func (shop) Describe(_ context.Context, req *testapi.OrderRequest) (*testapi.OrderResponse, error) {
	return &testapi.OrderResponse{Title: "tea for " + req.GetId()}, nil
}

// Two modules call each other in one transaction.
func ExampleTransport() {
	// The clients come first, and the transport opens when every method is registered
	transport := &inproc.Transport{}
	client := connect.NewClient(transport)
	orders := testapiconnect.NewOrdersClient(client)

	// A server for the calls between modules. Its chain has no authentication: put
	// recovery and observe here, and not what the network needs.
	modules := connect.NewServer()
	testapiconnect.RegisterLedgerHandler(modules, books{orders: orders})
	testapiconnect.RegisterOrdersHandler(modules, shop{ledger: testapiconnect.NewLedgerClient(client)})
	if err := rpc.CheckOptions(modules); err != nil {
		panic(err)
	}
	methods, err := rpc.Bind(modules, rpc.Name(rpcv1.Transport_TRANSPORT_INPROC),
		testapiconnect.LedgerPostProcedure, testapiconnect.OrdersPlaceProcedure, testapiconnect.OrdersDescribeProcedure)
	if err != nil {
		panic(err)
	}
	err = transport.Open(methods, func(ctx context.Context) error {
		_, err := current(ctx)
		return err
	})
	if err != nil {
		panic(err)
	}

	open := &tx{}
	_, err = orders.Place(context.WithValue(context.Background(), txInContext{}, open), &testapi.OrderRequest{Id: "a1"})
	fmt.Printf("%q %v\n", open.writes, err)

	_, err = orders.Place(context.Background(), &testapi.OrderRequest{})
	fmt.Println(err, inproc.NotStarted(err))
	// Output:
	// ["order a1" "post tea for a1"] <nil>
	// inproc: /netgex.testapi.v1.Orders/Place joins the transaction of its caller: no open transaction true
}
