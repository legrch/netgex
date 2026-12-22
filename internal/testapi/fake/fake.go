// Package fake implements the service of testapi and records what happened.
package fake

import (
	"context"
	"sync/atomic"

	"github.com/legrch/netgex/internal/testapi"
	"github.com/legrch/netgex/internal/testapi/testapiconnect"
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
