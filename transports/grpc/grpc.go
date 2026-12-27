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
	"connectrpc.com/connect/v2/connectproto"
	spb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	options "github.com/legrch/netgex/internal/contract"
	rpcv1 "github.com/legrch/netgex/proto/netgex/rpc/v1"
	"github.com/legrch/netgex/rpc"
)

// Service is a service to register.
type Service struct {
	// Name is its full name in the contract, such as "acme.v1.Billing".
	Name string
	// Implementation is what was registered on the connect.Server. Calls do not go
	// to it directly: gRPC interceptors find it in grpc.UnaryServerInfo.Server. Pass
	// the same instance, or they decide by the state of another one.
	Implementation any
}

// Register serves services of srv on registrar. It fails, naming the method, when
// a method of a service is missing on srv or streams, and registers nothing then.
// Call it before the server runs.
//
// A method whose option netgex.rpc.v1.method does not list GRPC is left out: a call of it
// is answered as one of a method that does not exist, and srv does not have to have it.
// Register fails when that leaves nothing of a service, and when an option contradicts
// itself, see rpc.CheckOptions. A service without the option is served whole.
//
// To gRPC the methods look as if they were registered there directly. The
// interceptors of the gRPC server run around the chain of srv, once for each
// call, and get the typed request. An error that is a *connect.Error itself comes to
// them as a gRPC status around it, with its code, message and details, or as "internal
// error" when it is from a call to another service. The logs of server.Server have its
// cause. Any other error comes to them unchanged, so the server needs what every gRPC
// server needs to keep private text off the wire, such as the error mapper of
// server.Server. Do not install the same policy both there and on srv: it would run twice.
//
// A method can set response metadata the gRPC way, with grpc.SetHeader and
// grpc.SetTrailer, which fail on the other transports. What it sets in the
// connect.CallInfo of its context is sent too, when the method succeeds.
func Register(registrar grpc.ServiceRegistrar, srv *connect.Server, services ...Service) error {
	if len(services) == 0 {
		return errors.New("grpc: no services to register")
	}
	descriptions := make([]*grpc.ServiceDesc, len(services))
	for i, service := range services {
		if slices.ContainsFunc(services[:i], func(other Service) bool { return other.Name == service.Name }) {
			return fmt.Errorf("grpc: %s is named twice", service.Name)
		}
		if service.Implementation == nil {
			return fmt.Errorf("grpc: %s has no implementation", service.Name)
		}
		var err error
		if descriptions[i], err = describe(srv, service.Name); err != nil {
			return fmt.Errorf("grpc: %w", err)
		}
	}
	for i, description := range descriptions {
		registrar.RegisterService(description, services[i].Implementation)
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
		contract := service.Methods().Get(i)
		if err := options.Check(contract); err != nil {
			return nil, err
		}
		if options.CheckTransport(contract, rpcv1.Transport_TRANSPORT_GRPC) != nil {
			continue // closed here, as the option itself is in order
		}
		public := string(contract.Name())
		procedure := options.Procedure(contract)
		if contract.IsStreamingClient() || contract.IsStreamingServer() {
			return nil, fmt.Errorf("%s streams", procedure)
		}
		bound, err := rpc.Bind(srv, func(protoreflect.MethodDescriptor) string { return public }, procedure)
		if err != nil {
			return nil, err
		}
		if bound[public].Descriptor() != contract { // possible for a method registered by hand
			return nil, fmt.Errorf("%s has the schema of another method", procedure)
		}
		request, err := protoregistry.GlobalTypes.FindMessageByName(contract.Input().FullName())
		if err != nil {
			return nil, fmt.Errorf("the request of %s: %w", procedure, err)
		}
		description.Methods = append(description.Methods, grpc.MethodDesc{
			MethodName: public, Handler: handler(bound[public], request),
		})
	}
	if len(description.Methods) == 0 && service.Methods().Len() > 0 {
		return nil, fmt.Errorf("the contract of %s opens no method here", name)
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
	resp, err := method.CallWithHeaders(ctx, callInfo(ctx), func(to proto.Message) error { return clone(to, from) })
	if err != nil {
		return nil, withStatus(err)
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

// statusError is a connect error as a gRPC status.
type statusError struct {
	from   *connect.Error
	status *status.Status
}

func (e *statusError) GRPCStatus() *status.Status { return e.status }
func (e *statusError) Error() string              { return e.from.Error() }
func (e *statusError) Unwrap() error              { return e.from }

// PrivateCause is for the logs of server.Server: Error leaves the cause out.
func (e *statusError) PrivateCause() error { return e.from.Unwrap() }

// remoteError is an error of a call to another service. Its text would go to the caller
// of a server without an error mapper.
type remoteError struct{ from *connect.Error }

func (*remoteError) Error() string         { return "internal error" }
func (e *remoteError) Unwrap() error       { return e.from }
func (e *remoteError) PrivateCause() error { return e.from }

// withStatus gives a connect error the status it stands for: gRPC knows only its own
// errors. One that a client got from another service is not an answer to this caller.
func withStatus(err error) error {
	from, ok := err.(*connect.Error) // one inside another error is not the answer
	if !ok || from == nil {
		return err
	}
	if from.IsRemote() {
		return &remoteError{from}
	}
	st := &spb.Status{
		Code:    int32(from.Code()), //nolint:gosec // the codes of connect are those of gRPC
		Message: strings.ToValidUTF8(from.Message(), "\uFFFD"),
	}
	for _, detail := range from.Details() {
		st.Details = append(st.Details, connectproto.ErrorDetailToAny(detail))
	}
	return &statusError{from, status.FromProto(st)}
}

// clone gives the method a request of its own: an interceptor of the chain may
// return before the method, and one of gRPC may then change the request it saw.
func clone(to, from proto.Message) error {
	want, got := to.ProtoReflect().Descriptor(), from.ProtoReflect().Descriptor()
	if want != got {
		return fmt.Errorf("grpc: the request is a %s, want a %s", got.FullName(), want.FullName())
	}
	proto.Merge(to, from)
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
		if !strings.HasSuffix(key, binary) {
			md.Append(key, values...)
			continue
		}
		for _, value := range values {
			for part := range strings.SplitSeq(value, ",") { // connect may join values
				// The method has succeeded, so what is not base64 goes as it is.
				part = strings.TrimSpace(part)
				if data, err := connect.DecodeBinaryHeader(part); err == nil {
					part = string(data)
				}
				md.Append(key, part)
			}
		}
	}
	return md
}
