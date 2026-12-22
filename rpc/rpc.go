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
	"sync/atomic"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// ErrParams reports that the JSON given to CallJSON is not a request of the
// method. The method did not run. The interceptors before it did.
var ErrParams = errors.New("rpc: invalid params")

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
// interceptor refuses is never decoded. info describes the call to interceptors
// and handlers, and may be nil. Response headers set by the method are in info
// afterwards.
//
// The response belongs to the method, which may keep it: do not change it.
func (m Method) Call(ctx context.Context, info *connect.CallInfo, decode func(proto.Message) error) (proto.Message, error) {
	if m.srv == nil {
		return nil, errors.New("rpc: the method is not bound")
	}
	stream := &unary{decode: decode}
	if err := m.srv.Call(ctx, m.spec.Procedure, info, stream); err != nil {
		return nil, err
	}
	if stream.response == nil {
		return nil, fmt.Errorf("rpc: %s returned neither a response nor an error", m.spec.Procedure)
	}
	return stream.response, nil
}

// CallJSON is Call for a request in protobuf JSON. It returns ErrParams when body
// is not a request of the method: malformed, of a wrong type, or with an unknown
// field. An empty body is not a request; a request without fields is {}. The
// caller limits the size of body.
func (m Method) CallJSON(ctx context.Context, info *connect.CallInfo, body []byte) (proto.Message, error) {
	if info == nil {
		info = &connect.CallInfo{}
	}
	info.Codec = "json"
	// An interceptor may give up on a method that still runs, hence the atomic.
	var malformed atomic.Bool
	resp, err := m.Call(ctx, info, func(req proto.Message) error {
		if err := protojson.Unmarshal(body, req); err != nil {
			malformed.Store(true)
			return ErrParams
		}
		return nil
	})
	if malformed.Load() {
		return nil, ErrParams
	}
	return resp, err
}

// unary is the stream of one unary call in memory.
type unary struct {
	decode   func(proto.Message) error
	received bool
	response proto.Message
}

func (s *unary) Receive(msg any) error {
	if s.received {
		return io.EOF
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
	if s.response != nil {
		return errors.New("rpc: a unary method sent two responses")
	}
	s.response = resp
	return nil
}
