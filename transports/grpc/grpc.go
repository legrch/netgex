// Package grpc serves the methods of a connect.Server on a grpc-go server, so
// that gRPC, and grpc-gateway in front of it, share one implementation and one
// interceptor chain with the other transports.
package grpc

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/legrch/netgex/rpc"
)

// Register serves the named services of srv, such as "acme.v1.Billing", on
// registrar. It fails, naming the method, when a method of a service is missing
// on srv or streams, and registers nothing then. Call it before the server runs.
//
// To gRPC the methods look as if they were registered there directly. The
// interceptors of the gRPC server run around the chain of srv, once for each
// call, and get the typed request. An error comes to them unchanged, so the
// server needs what every gRPC server needs to keep private text off the wire,
// such as the error mapper of server.Server. Do not install the same policy both
// there and on srv: it would run twice.
//
// A method can set response metadata the gRPC way, with grpc.SetHeader and
// grpc.SetTrailer, which fail on the other transports. What it sets in the
// connect.CallInfo of its context is sent too, when the method succeeds.
func Register(registrar grpc.ServiceRegistrar, srv *connect.Server, services ...string) error {
	if len(services) == 0 {
		return errors.New("grpc: no services to register")
	}
	descriptions := make([]*grpc.ServiceDesc, len(services))
	for i, name := range services {
		if slices.Contains(services[:i], name) {
			return fmt.Errorf("grpc: %s is named twice", name)
		}
		var err error
		if descriptions[i], err = describe(srv, name); err != nil {
			return fmt.Errorf("grpc: %w", err)
		}
	}
	for _, description := range descriptions {
		registrar.RegisterService(description, struct{}{})
	}
	return nil
}

func describe(srv *connect.Server, name string) (*grpc.ServiceDesc, error) {
	found, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(name))
	if err != nil {
		return nil, fmt.Errorf("service %s: %w", name, err)
	}
	service, ok := found.(protoreflect.ServiceDescriptor)
	if !ok {
		return nil, fmt.Errorf("%s is not a service", name)
	}
	description := &grpc.ServiceDesc{
		ServiceName: name, HandlerType: (*any)(nil), Metadata: service.ParentFile().Path(),
	}
	for i := range service.Methods().Len() {
		procedure := "/" + name + "/" + string(service.Methods().Get(i).Name())
		bound, err := rpc.Bind(srv, func(m protoreflect.MethodDescriptor) string { return string(m.Name()) }, procedure)
		if err != nil {
			return nil, err
		}
		for public, method := range bound {
			request, err := protoregistry.GlobalTypes.FindMessageByName(method.Descriptor().Input().FullName())
			if err != nil {
				return nil, fmt.Errorf("the request of %s: %w", procedure, err)
			}
			description.Methods = append(description.Methods, grpc.MethodDesc{
				MethodName: public, Handler: handler(method, request),
			})
		}
	}
	return description, nil
}

func handler(method rpc.Method, request protoreflect.MessageType) grpc.MethodHandler {
	return func(srv any, ctx context.Context, decode func(any) error, outer grpc.UnaryServerInterceptor) (any, error) {
		req := request.New().Interface()
		if err := decode(req); err != nil {
			return nil, err
		}
		call := func(ctx context.Context, req any) (any, error) { return invoke(ctx, method, req) }
		if outer == nil {
			return call(ctx, req)
		}
		return outer(ctx, req, &grpc.UnaryServerInfo{Server: srv, FullMethod: method.Spec().Procedure}, call)
	}
}

func invoke(ctx context.Context, method rpc.Method, req any) (any, error) {
	from, ok := req.(proto.Message)
	if !ok {
		return nil, fmt.Errorf("grpc: the request %T is not a protobuf message", req)
	}
	resp, err := method.CallWithHeaders(ctx, callInfo(ctx), func(to proto.Message) error { return share(to, from) })
	if err != nil {
		return nil, err
	}
	// Both fail only after the method sent its headers itself. The method has
	// succeeded, and an error now would say that it did not.
	if md := outgoing(resp.Header); len(md) > 0 {
		_ = grpc.SetHeader(ctx, md)
	}
	if md := outgoing(resp.Trailer); len(md) > 0 {
		_ = grpc.SetTrailer(ctx, md)
	}
	return resp.Message, nil
}

// share gives the method the request that the gRPC interceptors saw, without a
// copy of what the fields hold: a request may be large.
func share(to, from proto.Message) error {
	dst, src := to.ProtoReflect(), from.ProtoReflect()
	if dst.Descriptor() != src.Descriptor() {
		return fmt.Errorf("grpc: the request is a %s, want a %s", src.Descriptor().FullName(), dst.Descriptor().FullName())
	}
	src.Range(func(field protoreflect.FieldDescriptor, value protoreflect.Value) bool {
		dst.Set(field, value)
		return true
	})
	dst.SetUnknown(src.GetUnknown())
	return nil
}

// Binary values are bytes in gRPC metadata and base64 in connect headers.
const binary = "-bin"

func callInfo(ctx context.Context) *connect.CallInfo {
	info := &connect.CallInfo{Protocol: connect.ProtocolNameGRPC, Codec: connect.CodecNameProto}
	if from, ok := peer.FromContext(ctx); ok && from.Addr != nil {
		info.PeerAddr = from.Addr.String()
	}
	md, _ := metadata.FromIncomingContext(ctx)
	for key, values := range md {
		values = slices.Clone(values)
		if strings.HasSuffix(key, binary) {
			for i, value := range values {
				values[i] = connect.EncodeBinaryHeader([]byte(value))
			}
		}
		info.RequestHeader().SetValues(key, values)
	}
	return info
}

func outgoing(header *connect.Header) metadata.MD {
	md := metadata.MD{}
	for key, values := range header.All() {
		key = strings.ToLower(key)
		for _, value := range values {
			if strings.HasSuffix(key, binary) {
				if data, err := connect.DecodeBinaryHeader(value); err == nil {
					value = string(data)
				}
			}
			md.Append(key, value)
		}
	}
	return md
}
