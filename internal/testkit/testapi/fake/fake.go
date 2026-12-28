// Package fake implements the services of testapi and records what happened.
package fake

import (
	"context"
	"sync/atomic"

	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/legrch/netgex/internal/testkit/testapi"
	"github.com/legrch/netgex/internal/testkit/testapi/testapiconnect"
)

// Workspace implements the service. Its hooks may be nil.
type Workspace struct {
	Calls atomic.Int64
	// OnRead and OnApply replace the answer of a method.
	OnRead  func(context.Context, *testapi.ReadRequest) (*testapi.ReadResponse, error)
	OnApply func(context.Context, *testapi.ApplyRequest) (*testapi.ApplyResponse, error)
}

// Read implements the service.
func (w *Workspace) Read(ctx context.Context, req *testapi.ReadRequest) (*testapi.ReadResponse, error) {
	w.Calls.Add(1)
	if w.OnRead != nil {
		return w.OnRead(ctx, req)
	}
	return &testapi.ReadResponse{Content: "content of " + req.GetWorkspaceId(), Offset: req.Offset}, nil
}

// Apply implements the service.
func (w *Workspace) Apply(ctx context.Context, req *testapi.ApplyRequest) (*testapi.ApplyResponse, error) {
	revision := w.Calls.Add(1)
	if w.OnApply != nil {
		return w.OnApply(ctx, req)
	}
	return &testapi.ApplyResponse{Revision: uint64(revision)}, nil //nolint:gosec // a counter
}

// Search implements the service.
func (w *Workspace) Search(context.Context, *testapi.SearchRequest) (*testapi.ReadResponse, error) {
	w.Calls.Add(1)
	return &testapi.ReadResponse{}, nil
}

// Watch implements the service.
func (w *Workspace) Watch(context.Context, *testapi.ReadRequest, testapiconnect.WorkspaceWatchServerStream) error {
	w.Calls.Add(1)
	return nil
}

// Account implements the service, for connect and for grpc-go alike. Its hooks may
// be nil.
type Account struct {
	Calls atomic.Int64
	// OnShow and OnRename replace the answer of a method.
	OnShow   func(context.Context) (*testapi.AccountResponse, error)
	OnRename func(context.Context, *testapi.RenameRequest) (*testapi.AccountResponse, error)
}

// Show implements the service.
func (a *Account) Show(ctx context.Context, _ *emptypb.Empty) (*testapi.AccountResponse, error) {
	a.Calls.Add(1)
	if a.OnShow != nil {
		return a.OnShow(ctx)
	}
	return &testapi.AccountResponse{Name: "one", Plan: "free"}, nil
}

// Rename implements the service.
func (a *Account) Rename(ctx context.Context, req *testapi.RenameRequest) (*testapi.AccountResponse, error) {
	a.Calls.Add(1)
	if a.OnRename != nil {
		return a.OnRename(ctx, req)
	}
	return &testapi.AccountResponse{Name: req.GetName(), Plan: "free"}, nil
}

// Ledger implements the method Post, which only the own services may call, and no other.
type Ledger struct {
	testapiconnect.UnimplementedLedgerHandler
	Posts atomic.Int64
}

// Post implements the service.
func (l *Ledger) Post(_ context.Context, req *testapi.PostRequest) (*testapi.BalanceResponse, error) {
	l.Posts.Add(1)
	return &testapi.BalanceResponse{Amount: req.GetAmount()}, nil
}
