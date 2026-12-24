package interceptor

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"net/http"
	"net/netip"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"

	"github.com/legrch/netgex/clientaddr"
)

// addressKey is the metadata key in which the gateway tells the gRPC server where a
// request came from.
const addressKey = "netgex-client-address"

// Address carries the address of a client from the gateway to the gRPC server. The
// gateway calls that server like any client, over the network, so what it says has a
// proof that no other client knows.
type Address struct {
	source clientaddr.Source
	proof  string
}

// NewAddress returns an Address with a proof of its own.
func NewAddress(source clientaddr.Source) *Address {
	return &Address{source: source, proof: rand.Text()}
}

// Annotate returns the metadata of a request that came to the gateway. It says so when
// the address is not known, or the call would seem to come from the gateway.
func (a *Address) Annotate(_ context.Context, r *http.Request) metadata.MD {
	text := ""
	if addr, ok := a.source(r); ok && addr.IsValid() {
		text = addr.Unmap().WithZone("").String() // a zone may be no text for metadata
	}
	return metadata.Pairs(addressKey, a.proof+" "+text)
}

// Unary puts the address of the client in the context of a call.
func (a *Address) Unary(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
	return next(a.context(ctx), req)
}

// Stream puts the address of the client in the context of a call.
func (a *Address) Stream(srv any, stream grpc.ServerStream, _ *grpc.StreamServerInfo, next grpc.StreamHandler) error {
	return next(srv, &addressedStream{ServerStream: stream, ctx: a.context(stream.Context())})
}

type addressedStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *addressedStream) Context() context.Context { return s.ctx }

// context takes the key out of the metadata: a method that passes its metadata on, or
// writes it down, must not give the proof away.
func (a *Address) context(ctx context.Context) context.Context {
	values := metadata.ValueFromIncomingContext(ctx, addressKey)
	if len(values) > 0 {
		md, _ := metadata.FromIncomingContext(ctx)
		md.Delete(addressKey)
		ctx = metadata.NewIncomingContext(ctx, md)
	}
	return clientaddr.NewContext(ctx, a.of(ctx, values))
}

func (a *Address) of(ctx context.Context, values []string) netip.Addr {
	// A client may send the key too, over HTTP next to that of the gateway: only the
	// value with the proof counts
	for _, value := range values {
		proof, text, _ := strings.Cut(value, " ")
		if subtle.ConstantTimeCompare([]byte(proof), []byte(a.proof)) == 1 {
			addr, _ := clientaddr.Parse(text)
			return addr
		}
	}
	if p, ok := peer.FromContext(ctx); ok && p.Addr != nil {
		addr, _ := clientaddr.Parse(p.Addr.String())
		return addr
	}
	return netip.Addr{}
}
