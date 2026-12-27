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
	if Has(method, rpcv1.Transport_TRANSPORT_HTTP) && !Has(method, rpcv1.Transport_TRANSPORT_GRPC) {
		return fmt.Errorf("%s has the transport TRANSPORT_HTTP and not TRANSPORT_GRPC: grpc-gateway serves HTTP by calls to "+
			"the gRPC server, where anybody else can call the method too", Procedure(method))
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

// CheckTransport fails, naming the method, when its option contradicts itself or does
// not list transport. A method without the option passes. Every transport asks it before
// it makes a method callable: the name of a method comes from a function of the
// application, which may not look at the option.
func CheckTransport(method protoreflect.MethodDescriptor, transport rpcv1.Transport) error {
	if Options(method) == nil {
		return nil
	}
	if err := Check(method); err != nil {
		return err
	}
	if !Has(method, transport) {
		return fmt.Errorf("the contract of %s does not list %s", Procedure(method), transport)
	}
	return nil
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
	return CheckTransport(contract, rpcv1.Transport_TRANSPORT_GRPC)
}

// Procedure returns the name of a method as calls have it.
func Procedure(method protoreflect.MethodDescriptor) string {
	return "/" + string(method.Parent().FullName()) + "/" + string(method.Name())
}
