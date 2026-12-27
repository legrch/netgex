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

// books is the module that owns the ledger.
type books struct {
	testapiconnect.UnimplementedLedgerHandler
}

func (books) Post(ctx context.Context, req *testapi.PostRequest) (*testapi.BalanceResponse, error) {
	open, err := current(ctx)
	if err != nil {
		return nil, err
	}
	open.writes = append(open.writes, "ledger")
	return &testapi.BalanceResponse{Amount: req.GetAmount()}, nil
}

// orders is its neighbor. It knows the contract and not the module.
type orders struct{ ledger testapiconnect.LedgerClient }

func (o orders) Place(ctx context.Context) error {
	open, err := current(ctx)
	if err != nil {
		return err
	}
	open.writes = append(open.writes, "order")
	_, err = o.ledger.Post(ctx, &testapi.PostRequest{Account: "a1", Amount: 100})
	return err
}

// One module calls another in its own transaction.
func ExampleNew() {
	// A server for the calls between modules. Its chain has no authentication: put
	// recovery and observe here, and not what the network needs.
	modules := connect.NewServer()
	testapiconnect.RegisterLedgerHandler(modules, books{})
	if err := rpc.CheckOptions(modules); err != nil {
		panic(err)
	}
	methods, err := rpc.Bind(modules, rpc.Name(rpcv1.Transport_TRANSPORT_INPROC), testapiconnect.LedgerPostProcedure)
	if err != nil {
		panic(err)
	}
	transport, err := inproc.New(methods, func(ctx context.Context) error {
		_, err := current(ctx)
		return err
	})
	if err != nil {
		panic(err)
	}
	shop := orders{ledger: testapiconnect.NewLedgerClient(connect.NewClient(transport))}

	open := &tx{}
	err = shop.Place(context.WithValue(context.Background(), txInContext{}, open))
	fmt.Println(open.writes, err)

	_, err = shop.ledger.Post(context.Background(), &testapi.PostRequest{})
	fmt.Println(err, inproc.NotStarted(err))
	// Output:
	// [order ledger] <nil>
	// inproc: /netgex.testapi.v1.Ledger/Post joins the transaction of its caller: no open transaction true
}
