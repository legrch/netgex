package interceptor

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"

	"github.com/legrch/netgex/clientaddr"
)

type contextStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s contextStream) Context() context.Context { return s.ctx }

func TestAddress(t *testing.T) {
	client := netip.MustParseAddr("203.0.113.7")
	known := NewAddress(func(*http.Request) (netip.Addr, bool) { return client, true })
	unknown := NewAddress(func(*http.Request) (netip.Addr, bool) { return client, false })
	invalid := NewAddress(func(*http.Request) (netip.Addr, bool) { return netip.Addr{}, true })
	zoned := NewAddress(func(*http.Request) (netip.Addr, bool) { return netip.MustParseAddr("fe80::1%сеть"), true })
	request := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	forged := metadata.Pairs(addressKey, "guess 198.51.100.1")
	tcp := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 4711}

	assert.Equal(t, []string{zoned.proof + " fe80::1"}, zoned.Annotate(t.Context(), request).Get(addressKey))

	for name, tt := range map[string]struct {
		address *Address
		md      metadata.MD
		peer    net.Addr
		want    string
	}{
		"through the gateway":    {known, known.Annotate(t.Context(), request), tcp, "203.0.113.7"},
		"with a forged value":    {known, metadata.Join(forged, known.Annotate(t.Context(), request)), tcp, "203.0.113.7"},
		"unknown to the gateway": {unknown, unknown.Annotate(t.Context(), request), tcp, clientaddr.Unknown},
		"an invalid address":     {invalid, invalid.Annotate(t.Context(), request), tcp, clientaddr.Unknown},
		"a zone":                 {zoned, zoned.Annotate(t.Context(), request), tcp, "fe80::/64"},
		"direct":                 {known, metadata.MD{}, tcp, "192.0.2.1"},
		"direct and forged":      {known, forged, tcp, "192.0.2.1"},
		"by another gateway":     {known, unknown.Annotate(t.Context(), request), tcp, "192.0.2.1"},
		"a socket without one":   {known, metadata.MD{}, &net.UnixAddr{Name: "/tmp/s"}, clientaddr.Unknown},
		"no peer":                {known, metadata.MD{}, nil, clientaddr.Unknown},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := metadata.NewIncomingContext(t.Context(), metadata.Join(tt.md, metadata.Pairs("kept", "yes")))
			if tt.peer != nil {
				ctx = peer.NewContext(ctx, &peer.Peer{Addr: tt.peer})
			}
			check := func(ctx context.Context) {
				assert.Equal(t, tt.want, clientaddr.Key(ctx))
				md, _ := metadata.FromIncomingContext(ctx)
				assert.Equal(t, metadata.Pairs("kept", "yes"), md, "the proof is not for the method")
			}
			_, err := tt.address.Unary(ctx, nil, nil, func(ctx context.Context, _ any) (any, error) { check(ctx); return nil, nil })
			require.NoError(t, err)
			require.NoError(t, tt.address.Stream(nil, contextStream{ctx: ctx}, nil, func(_ any, stream grpc.ServerStream) error {
				check(stream.Context())
				return nil
			}))
		})
	}
}
