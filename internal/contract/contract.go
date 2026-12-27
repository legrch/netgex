// Package contract reads what the option netgex.rpc.v1.method says about a method.
package contract

import (
	"fmt"
	"slices"

	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	rpcv1 "github.com/legrch/netgex/proto/netgex/rpc/v1"
)

// Options returns the option of a method, or nil when the contract does not use it.
func Options(method protoreflect.MethodDescriptor) *rpcv1.MethodOptions {
	if method == nil || !proto.HasExtension(method.Options(), rpcv1.E_Method) {
		return nil
	}
	options, _ := proto.GetExtension(method.Options(), rpcv1.E_Method).(*rpcv1.MethodOptions)
	return options
}

// Check fails, naming the method, when its option contradicts itself.
func Check(method protoreflect.MethodDescriptor) error {
	options := Options(method)
	transports := options.GetTransports()
	for i, transport := range transports {
		_, known := rpcv1.Transport_name[int32(transport)]
		switch {
		case !known || transport == rpcv1.Transport_TRANSPORT_UNSPECIFIED:
			return fmt.Errorf("%s has the transport %s", Procedure(method), transport)
		case slices.Contains(transports[:i], transport):
			return fmt.Errorf("%s has the transport %s twice", Procedure(method), transport)
		case options.GetJoinsTransaction() && transport != rpcv1.Transport_TRANSPORT_INPROC:
			return fmt.Errorf("%s joins the transaction of its caller and cannot have the transport %s", Procedure(method), transport)
		case options.GetName() == "" && needsName(transport):
			return fmt.Errorf("%s has the transport %s and no name", Procedure(method), transport)
		}
	}
	if options != nil && !Has(method, rpcv1.Transport_TRANSPORT_HTTP) && proto.HasExtension(method.Options(), annotations.E_Http) {
		return fmt.Errorf("%s has a path of google.api.http and not the transport TRANSPORT_HTTP", Procedure(method))
	}
	return nil
}

// needsName reports whether a method has to have a name of its own on transport.
func needsName(transport rpcv1.Transport) bool {
	return transport == rpcv1.Transport_TRANSPORT_CLI || transport == rpcv1.Transport_TRANSPORT_MCP
}

// Has reports whether the option of a method names one of transports.
func Has(method protoreflect.MethodDescriptor, transports ...rpcv1.Transport) bool {
	return slices.ContainsFunc(Options(method).GetTransports(), func(transport rpcv1.Transport) bool {
		return slices.Contains(transports, transport)
	})
}

// OnGRPC reports whether a method may be served on a gRPC server: unless its option
// says otherwise. grpc-gateway calls that server, so a method on HTTP is there too.
func OnGRPC(method protoreflect.MethodDescriptor) bool {
	return Options(method) == nil || Has(method, rpcv1.Transport_TRANSPORT_GRPC, rpcv1.Transport_TRANSPORT_HTTP)
}

// CheckGRPC fails, naming the method, when a gRPC server serves a method that its
// option keeps off it. A service without a descriptor in this process has no options.
func CheckGRPC(service, method string) error {
	found, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(service))
	if err != nil {
		return nil //nolint:nilerr // see above
	}
	described, ok := found.(protoreflect.ServiceDescriptor)
	if !ok {
		return nil
	}
	contract := described.Methods().ByName(protoreflect.Name(method))
	if contract == nil {
		return nil
	}
	if err := Check(contract); err != nil {
		return err
	}
	if !OnGRPC(contract) {
		return fmt.Errorf("%s is registered on the gRPC server, and its contract does not open it there", Procedure(contract))
	}
	return nil
}

// Procedure returns the name of a method as calls have it.
func Procedure(method protoreflect.MethodDescriptor) string {
	return "/" + string(method.Parent().FullName()) + "/" + string(method.Name())
}
