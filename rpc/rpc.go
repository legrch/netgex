// Package rpc calls the methods registered on a connect.Server from transports
// that are not HTTP: a pipe, a command line, a tool of an assistant.
//
// The server is the registry and the interceptor chain. A transport opens
// methods with Bind and calls them with Method.Call or Method.CallJSON; there is
// no way around the chain. The error of a method comes back as it is, and
// errx.Find tells the transport whether the application classified it.
package rpc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Method is a unary method opened on one transport. Bind makes it; the zero
// Method fails every call.
type Method struct {
	srv  *connect.Server
	spec connect.Spec
	desc protoreflect.MethodDescriptor
}

// Spec returns the method's connect specification.
func (m Method) Spec() connect.Spec { return m.spec }

// Descriptor returns the method's protobuf descriptor.
func (m Method) Descriptor() protoreflect.MethodDescriptor { return m.desc }

// Bind opens procedures, such as "/acme.v1.Billing/GetPlan", on a transport and
// returns them by the name they have there. name reads that name from the
// contract, usually from an option of the application, and returns "" for a
// method the contract keeps off the transport. A method opens only when both
// agree: the contract names it and the application lists it.
//
// Command and Tool read the names in the options of netgex.api. Bind does not know the
// transport, so it cannot check that the options open a method there. transports/cli,
// transports/mcp and transports/schedule check that themselves, whatever name returned,
// and transports/grpc, which serves a service whole, refuses options that contradict
// each other. transports/stream and transports/inproc open whatever they are given. There,
// as in a transport of your own, such as a JSON-RPC loop over CallJSON, only name keeps
// a method off: refuse one that IsInternal when strangers can call.
//
// Bind fails, naming the method, when a procedure is not registered on srv, is
// not a unary protobuf method, has no name, or shares its name with another. Call
// it after the services are registered, and treat an error as fatal.
func Bind(srv *connect.Server, name func(protoreflect.MethodDescriptor) string, procedures ...string) (map[string]Method, error) {
	bound := make(map[string]Method, len(procedures))
	found := make(map[string]bool, len(procedures))
	for spec := range srv.Specs() {
		if !slices.Contains(procedures, spec.Procedure) {
			continue
		}
		found[spec.Procedure] = true
		desc, ok := spec.Schema.(protoreflect.MethodDescriptor)
		if !ok || spec.StreamType != connect.StreamTypeUnary {
			return nil, fmt.Errorf("rpc: %s is not a unary protobuf method", spec.Procedure)
		}
		public := name(desc)
		if public == "" {
			return nil, fmt.Errorf("rpc: %s has no name on this transport", spec.Procedure)
		}
		if other, taken := bound[public]; taken {
			return nil, fmt.Errorf("rpc: %q names both %s and %s", public, other.spec.Procedure, spec.Procedure)
		}
		bound[public] = Method{srv: srv, spec: spec, desc: desc}
	}
	for _, procedure := range procedures {
		if !found[procedure] {
			return nil, fmt.Errorf("rpc: %s is not registered", procedure)
		}
	}
	return bound, nil
}

// Call runs the method once through the server's interceptors. decode fills the
// typed request; it runs when the method asks for the request, so a call that an
// interceptor refuses is never decoded. A call whose ctx ended by then is not
// decoded either and returns the error of ctx. So until decode has returned nil
// the method has not started, and after that it may take effect whatever Call
// returns. info describes the caller to interceptors
// and handlers, may be nil, and is only read. What a method puts in the response
// headers and trailers is dropped; see CallWithHeaders.
//
// When an interceptor gives up on a method and returns first, the call is over:
// decode does not run after Call returned, and a method that had not received its
// request by then never starts. One that had may still take effect.
//
// The response belongs to the method, which may keep it: do not change it.
func (m Method) Call(ctx context.Context, info *connect.CallInfo, decode func(proto.Message) error) (proto.Message, error) {
	resp, err := m.CallWithHeaders(ctx, info, decode)
	if err != nil {
		return nil, err
	}
	return resp.Message, nil
}

// Response is what a method answered.
type Response struct {
	Message proto.Message
	// Header and Trailer are what the method set in the connect.CallInfo of its
	// context. An error comes without them: the method may still run then.
	Header, Trailer *connect.Header
}

// CallWithHeaders is Call for a transport that has response headers.
func (m Method) CallWithHeaders(
	ctx context.Context, info *connect.CallInfo, decode func(proto.Message) error,
) (*Response, error) {
	if m.srv == nil {
		return nil, errors.New("rpc: the method is not bound")
	}
	stream, own := &unary{over: ctx.Err, decode: decode}, m.callInfo(info)
	err := m.srv.Call(ctx, m.spec.Procedure, own, stream)
	message := stream.end()
	if err != nil {
		return nil, err
	}
	if message == nil {
		return nil, fmt.Errorf("rpc: %s returned neither a response nor an error", m.spec.Procedure)
	}
	return &Response{Message: message, Header: own.ResponseHeader(), Trailer: own.ResponseTrailer()}, nil
}

// callInfo gives the call its own copy, which an abandoned method may go on
// using, with the specification of this method whatever the caller wrote there.
func (m Method) callInfo(from *connect.CallInfo) *connect.CallInfo {
	own := &connect.CallInfo{Spec: m.spec}
	if from != nil {
		own.PeerAddr, own.Protocol, own.Codec, own.TransportInfo = from.PeerAddr, from.Protocol, from.Codec, from.TransportInfo
		for key, values := range from.RequestHeader().All() {
			own.RequestHeader().SetValues(key, slices.Clone(values))
		}
	}
	return own
}

// CallJSON is Call for a request in protobuf JSON. When body is not a request of
// the method, because it is malformed, of a wrong type or has an unknown field,
// the method does not run and IsInvalidParams reports the error. An empty body is
// not a request; a request without fields is {}. The caller limits the size of
// body and may reuse it once CallJSON returned.
func (m Method) CallJSON(ctx context.Context, info *connect.CallInfo, body []byte) (proto.Message, error) {
	malformed := false // written by decode, which ends before Call returns
	resp, err := m.Call(ctx, info, func(req proto.Message) error {
		if err := protojson.Unmarshal(body, req); err != nil {
			malformed = true
			return invalidParams{}
		}
		return nil
	})
	if malformed {
		return nil, invalidParams{}
	}
	if IsInvalidParams(err) {
		// The method ran, and this is the answer to a call it made itself.
		return nil, fmt.Errorf("rpc: inside %s: %w", m.spec.Procedure, err)
	}
	return resp, err
}

// IsInvalidParams reports whether err, as CallJSON returned it, means that the
// JSON was not a request of the method and the method did not run. It does not
// unwrap: a method that fails because a call of its own had invalid params did
// run, and may have taken effect.
func IsInvalidParams(err error) bool {
	_, ok := err.(invalidParams) // not errors.As, see above
	return ok
}

type invalidParams struct{}

func (invalidParams) Error() string { return "rpc: invalid params" }

// unary is the stream of one unary call in memory. The lock makes the end of the
// call final for a method that still runs.
type unary struct {
	over   func() error // why the caller no longer waits
	decode func(proto.Message) error

	mu       sync.Mutex
	received bool
	ended    bool
	response proto.Message
}

var errEnded = errors.New("rpc: the call has ended")

func (s *unary) end() proto.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ended = true
	return s.response
}

func (s *unary) Receive(msg any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return errEnded
	}
	if s.received {
		return io.EOF
	}
	if err := s.over(); err != nil {
		return err
	}
	s.received = true
	req, ok := msg.(proto.Message)
	if !ok {
		return fmt.Errorf("rpc: the request %T is not a protobuf message", msg)
	}
	return s.decode(req)
}

func (*unary) SendHeaders() error { return nil }

func (s *unary) Send(msg any) error {
	resp, ok := msg.(proto.Message)
	if !ok || !resp.ProtoReflect().IsValid() {
		return fmt.Errorf("rpc: the response %T is not a protobuf message", msg)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return errEnded
	}
	if s.response != nil {
		return errors.New("rpc: a unary method sent two responses")
	}
	s.response = resp
	return nil
}
