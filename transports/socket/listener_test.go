//go:build darwin || linux

package socket

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"os"
	"testing"

	"github.com/legrch/netgex/transports/stream"
)

func TestAFailedAcceptEndsServe(t *testing.T) {
	path := socketPath(t)
	listener, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	server, err := stream.New(nil, "v1")
	if err != nil {
		t.Fatal(err)
	}
	_ = listener.net.Close() // not by the end of the context

	if err := listener.Serve(context.Background(), server); !errors.Is(err, net.ErrClosed) {
		t.Errorf("Serve: %v", err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the socket is still there: %v", err)
	}
}
