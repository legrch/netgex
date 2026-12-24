// Package clientaddr says which network address a call came from, for a limit on
// callers that have no account yet. server.WithClientAddress puts it in the context of
// every call.
package clientaddr

import (
	"context"
	"net/http"
	"net/netip"
	"strings"
)

// subscriberBits is the part of an IPv6 address that one subscriber is given. They can
// use any address in it.
const subscriberBits = 64

// Unknown is the key of the calls whose address is not known. They share it, so that
// hiding the address is no way around a limit.
const Unknown = "unknown"

// Source finds the address of the client in a request that came to the gateway, or
// reports that it cannot. It must believe only what a proxy of yours has written: a
// client can send any header.
type Source func(r *http.Request) (netip.Addr, bool)

// Forwarded returns a Source for a gateway behind a number of proxies that each add the
// address they were called from to the end of X-Forwarded-For. What stands before their
// entries is the claim of the client and is not used. Without proxies the client is
// whoever opened the connection, and the header is not read.
//
// The number must be exact. With too few the address is that of a proxy, which all the
// clients then share. With too many it is what the client claims. A request with fewer
// entries than proxies did not come through all of them, and has no address. It panics
// if the number is negative.
func Forwarded(proxies int) Source {
	if proxies < 0 {
		panic("clientaddr: a negative number of proxies")
	}
	return func(r *http.Request) (netip.Addr, bool) {
		if proxies == 0 {
			return Parse(r.RemoteAddr)
		}
		// The last proxy is the connection itself: its entry is not in the header, and
		// the first one of yours has written the client.
		var entries []string
		for _, line := range r.Header.Values("X-Forwarded-For") {
			for entry := range strings.SplitSeq(line, ",") {
				if entry = strings.TrimSpace(entry); entry != "" {
					entries = append(entries, entry)
				}
			}
		}
		if len(entries) < proxies {
			return netip.Addr{}, false
		}
		return Parse(entries[len(entries)-proxies])
	}
}

// Header returns a Source for a gateway behind a proxy that writes the address of the
// client in a header of its own, such as Fly-Client-IP, and replaces what the client
// sent there. Every request must come through that proxy: whoever reaches the gateway
// past it chooses its address. A request without the header, or with several, has none.
func Header(name string) Source {
	return func(r *http.Request) (netip.Addr, bool) {
		values := r.Header.Values(name)
		if len(values) != 1 {
			return netip.Addr{}, false
		}
		return Parse(values[0])
	}
}

// Parse reads an address with or without a port. It drops the zone, and gives an IPv4
// address that is written as IPv6 its usual form, so one client has one address.
func Parse(text string) (netip.Addr, bool) {
	text = strings.TrimSpace(text)
	addr, err := netip.ParseAddr(text)
	if err != nil {
		withPort, err := netip.ParseAddrPort(text)
		if err != nil {
			return netip.Addr{}, false
		}
		addr = withPort.Addr()
	}
	return addr.Unmap().WithZone(""), true
}

type contextKey struct{}

// NewContext returns a context that says where the call came from. The server does it;
// tests of a method can too. The zero address says that it is not known.
func NewContext(ctx context.Context, addr netip.Addr) context.Context {
	return context.WithValue(ctx, contextKey{}, addr)
}

// FromContext returns the address the call came from, or false when it is not known,
// which includes a server without server.WithClientAddress.
func FromContext(ctx context.Context) (netip.Addr, bool) {
	addr, _ := ctx.Value(contextKey{}).(netip.Addr)
	return addr, addr.IsValid()
}

// Key returns what to count the calls of a client by: see KeyOf.
func Key(ctx context.Context) string {
	addr, _ := FromContext(ctx)
	return KeyOf(addr)
}

// KeyOf returns an IPv4 address as it is, the /64 network of an IPv6 address, as one
// subscriber has all of its addresses, and Unknown for the zero address.
func KeyOf(addr netip.Addr) string {
	if !addr.IsValid() {
		return Unknown
	}
	addr = addr.Unmap().WithZone("")
	if addr.Is4() {
		return addr.String()
	}
	return netip.PrefixFrom(addr, subscriberBits).Masked().String()
}
