// Package socket serves the methods of a stream.Server on a Unix socket, so that
// processes of one user can call a program that has no port. Listen and
// Listener.Serve are the side of that program, Dial the side of the caller, which
// gives the connection to stream.NewClient. The package stream says what goes over
// a connection.
//
// # What it guards
//
// Other users of the machine cannot call the program. The socket is in a directory
// that only the current user can enter, and both sides ask the system for the user
// of the process at the other end before a byte is read: a Listener closes the
// connection of another user, and Dial refuses a server of another user.
//
// It does not guard against another program of the same user: that may connect and
// call every method served, and may replace what is at the path. In a user namespace
// of Linux, all users that the namespace does not map look like one, usually 65534: a
// program that runs as that user there cannot tell them from itself.
//
// # The directory
//
// The parent of the path is the directory of the socket. Listen makes it with mode
// 0700 when it is missing, though not the ones above it. It has to be a directory
// and no symbolic link, of the current user, with permissions of exactly 0700. An
// access control list of macOS, which may admit others all the same, is not looked at;
// the check of the peer refuses them.
//
// The directories above it are not checked. The caller chooses a path in which no other
// user can rename them, such as one in the home directory or in the temporary directory.
//
// # After a crash
//
// A Listener removes its socket at its end, and a program that crashed leaves it
// behind. Listen never removes what is at the path: it fails with fs.ErrExist. A
// program that may have crashed makes a new directory with os.MkdirTemp at each
// start, puts the socket into it and tells its callers the path.
//
// The package works on macOS and Linux. Elsewhere Listen and Dial fail with
// errors.ErrUnsupported.
package socket

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
)

const (
	defaultMaxConnections = 32
	private               = fs.FileMode(0o700)
)

// Option configures a Listener.
type Option func(*options)

type options struct {
	connections int
	logger      *slog.Logger
}

// WithMaxConnections sets how many connections a Listener serves at once. The
// default is 32. One more is closed at once, before a byte of it is read.
func WithMaxConnections(n int) Option { return func(o *options) { o.connections = n } }

// WithLogger sets where a Listener writes of the connections that it refused or that
// failed. The default is slog.Default. The stream.Server has a logger of its own.
func WithLogger(logger *slog.Logger) Option { return func(o *options) { o.logger = logger } }

// Listen makes the socket at path, which has to be absolute and clean, in a private
// directory: see the package comment. When something is at path already, the error
// matches fs.ErrExist and nothing is touched.
//
// The Listener is served with Serve, or else closed with Close.
func Listen(path string, opts ...Option) (*Listener, error) {
	o := options{connections: defaultMaxConnections}
	for _, opt := range opts {
		opt(&o)
	}
	if o.connections <= 0 {
		return nil, errors.New("socket: not a limit of connections")
	}
	if o.logger == nil {
		o.logger = slog.Default()
	}
	if err := checkPath(path); err != nil {
		return nil, err
	}
	if err := directory(filepath.Dir(path)); err != nil {
		return nil, err
	}
	// Binding alone would follow a symbolic link that leads nowhere, and make the socket there
	if _, err := os.Lstat(path); err == nil {
		return nil, taken(path)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("socket: %w", err)
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if errors.Is(err, syscall.EADDRINUSE) { // it came since
		return nil, taken(path)
	}
	if err != nil {
		return nil, fmt.Errorf("socket: %w", err)
	}
	// Close would remove whatever is at the path by then
	listener.SetUnlinkOnClose(false)
	file, err := os.Lstat(path)
	if err != nil {
		_ = listener.Close()
		return nil, fmt.Errorf("socket: %w", err)
	}
	return &Listener{net: listener, path: path, file: file, options: o}, nil
}

func taken(path string) error {
	return fmt.Errorf("socket: something is at %s already: %w", path, fs.ErrExist)
}

// Dial connects to the socket at path and checks that the process of the server
// belongs to the current user. The connection is what stream.NewClient takes, as its
// reader and as its writer.
func Dial(ctx context.Context, path string) (net.Conn, error) {
	if err := checkPath(path); err != nil {
		return nil, err
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		return nil, fmt.Errorf("socket: %w", err)
	}
	if err := sameUser(conn); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("socket: the server is refused: %w", err)
	}
	return conn, nil
}

// checkPath refuses a path that no socket of this package can have.
func checkPath(path string) error {
	switch {
	case !supported:
		return fmt.Errorf("socket: on %s: %w", runtime.GOOS, errors.ErrUnsupported)
	// The system would resolve "link/.." otherwise than the check of the directory
	case !filepath.IsAbs(path) || filepath.Clean(path) != path:
		return fmt.Errorf("socket: the path %q is not absolute and clean", path)
	case len(path) >= pathLimit:
		return fmt.Errorf("socket: the path has %d bytes, and this system holds the path of a socket in %d bytes, "+
			"with the zero that ends it", len(path), pathLimit)
	}
	return nil
}

// directory makes dir when it is missing, and checks that it is private.
func directory(dir string) error {
	if err := os.Mkdir(dir, private); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("socket: %w", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("socket: %w", err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("socket: the directory %s is a symbolic link", dir)
	}
	if !info.IsDir() {
		return fmt.Errorf("socket: %s is not a directory", dir)
	}
	if user, known := owner(info); !known || user != currentUser() {
		return fmt.Errorf("socket: the directory %s does not belong to the current user", dir)
	}
	if mode := info.Mode().Perm(); mode != private {
		return fmt.Errorf("socket: the directory %s has the permissions %#o, not %#o", dir, mode, private)
	}
	return nil
}
