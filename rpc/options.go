package rpc

import (
	"fmt"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/legrch/netgex/internal/contract"
	rpcv1 "github.com/legrch/netgex/proto/netgex/rpc/v1"
)

// Options returns the option netgex.rpc.v1.method of a method, or nil when the
// contract does not use it.
func Options(method protoreflect.MethodDescriptor) *rpcv1.MethodOptions {
	return contract.Options(method)
}

// CheckOptions checks the option netgex.rpc.v1.method of every method registered on
// srv. It fails, naming the method, when a transport is unspecified, unknown or listed
// twice, when CLI or MCP is listed and the method has no name, when a method that joins
// the transaction of its caller is open on anything but INPROC, when HTTP is listed
// without GRPC, because grpc-gateway serves HTTP by calls to the gRPC server, and when a
// method has a path of google.api.http and does not list HTTP. A
// path in a separate file for grpc-gateway is not seen. Methods without the option pass.
// Call it when the services are registered, and treat an error as fatal.
func CheckOptions(srv *connect.Server) error {
	for spec := range srv.Specs() {
		method, ok := spec.Schema.(protoreflect.MethodDescriptor)
		if !ok {
			continue
		}
		if err := contract.Check(method); err != nil {
			return fmt.Errorf("rpc: %w", err)
		}
	}
	return nil
}

// Name returns a function for Bind that opens on transport the methods whose option
// netgex.rpc.v1.method lists it, and none whose option CheckOptions refuses. The name
// is the one of the option, as it is written there; to give a transport another style,
// wrap the function.
//
// Without a name in the option, and always on INPROC, GRPC and HTTP, where the contract
// itself names the methods, it is the procedure, such as "/acme.v1.Billing/GetPlan".
func Name(transport rpcv1.Transport) func(protoreflect.MethodDescriptor) string {
	return func(method protoreflect.MethodDescriptor) string {
		if !contract.Has(method, transport) || contract.Check(method) != nil {
			return ""
		}
		switch transport {
		case rpcv1.Transport_TRANSPORT_INPROC, rpcv1.Transport_TRANSPORT_GRPC, rpcv1.Transport_TRANSPORT_HTTP:
			return contract.Procedure(method)
		}
		if name := contract.Options(method).GetName(); name != "" {
			return name
		}
		return contract.Procedure(method)
	}
}
