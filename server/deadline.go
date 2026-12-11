package server

import (
	"context"
	"fmt"
	"time"

	"google.golang.org/grpc"
)

// DeadlinePolicy sets server-side time limits for gRPC calls. An earlier caller
// deadline still applies. All durations must be nonnegative.
type DeadlinePolicy struct {
	Unary  time.Duration // Default for unary calls. Zero adds no deadline.
	Stream time.Duration // Default for streaming calls. Zero adds no deadline.

	// Methods overrides either default by full gRPC method name, such as
	// /example.v1.Service/Method. Zero adds no deadline for that method.
	Methods map[string]time.Duration
}

func (p DeadlinePolicy) validate() error {
	if p.Unary < 0 {
		return fmt.Errorf("deadline policy: unary default must be nonnegative, got %s", p.Unary)
	}
	if p.Stream < 0 {
		return fmt.Errorf("deadline policy: stream default must be nonnegative, got %s", p.Stream)
	}
	for method, d := range p.Methods {
		if d < 0 {
			return fmt.Errorf("deadline policy: duration for %q must be nonnegative, got %s", method, d)
		}
	}
	return nil
}

func (p DeadlinePolicy) duration(method string, fallback time.Duration) time.Duration {
	if d, ok := p.Methods[method]; ok {
		return d
	}
	return fallback
}

func (p DeadlinePolicy) unary(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	d := p.duration(info.FullMethod, p.Unary)
	if d == 0 {
		return handler(ctx, req)
	}
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	return handler(ctx, req)
}

func (p DeadlinePolicy) stream(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	d := p.duration(info.FullMethod, p.Stream)
	if d == 0 {
		return handler(srv, stream)
	}
	ctx, cancel := context.WithTimeout(stream.Context(), d)
	defer cancel()
	return handler(srv, deadlineStream{ServerStream: stream, ctx: ctx})
}

type deadlineStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s deadlineStream) Context() context.Context { return s.ctx }
