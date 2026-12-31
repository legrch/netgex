package socket

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"sync"
	"time"

	"github.com/legrch/netgex/internal/safe"
	"github.com/legrch/netgex/transports/stream"
)

// Listener is a socket that Listen made.
type Listener struct {
	net     *net.UnixListener
	path    string
	file    fs.FileInfo // of the socket, to remove that file only
	options options

	mu   sync.Mutex
	used bool // served or closed
}

// Serve accepts connections and serves each with server.Serve until ctx ends. Then
// it removes the socket, accepts no more, lets every connection drain as
// stream.Server.Serve does and returns nil after the last. When accept fails otherwise,
// it returns that error after the same end. An error or a panic of one connection is
// logged and ends that one only.
//
// The limits and the modes of server are of each connection alone. Serve works
// once, and not after Close.
func (l *Listener) Serve(ctx context.Context, server *stream.Server) error {
	if !l.take() {
		return errors.New("socket: the listener was served or closed already")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// A time that has passed ends the accept and leaves the socket open: see remove
	stop := context.AfterFunc(ctx, func() { _ = l.net.SetDeadline(time.Unix(1, 0)) })
	defer stop()

	var connections sync.WaitGroup
	slots := make(chan struct{}, l.options.connections)
	var failure error
	for {
		conn, err := l.net.AcceptUnix()
		if err != nil {
			if ctx.Err() == nil {
				failure = fmt.Errorf("socket: accept: %w", err)
			}
			break
		}
		if err := sameUser(conn); err != nil {
			_ = conn.Close()
			safe.Logger(l.options.logger).WarnContext(ctx, "connection refused", slog.Any("error", err))
			continue
		}
		select {
		case slots <- struct{}{}:
		default:
			_ = conn.Close()
			continue
		}
		connections.Go(func() {
			defer func() { <-slots }()
			l.serve(ctx, server, conn)
		})
	}
	cancel()
	l.remove()
	_ = l.net.Close()
	connections.Wait()
	return failure
}

// serve is one connection, on a goroutine of its own.
func (l *Listener) serve(ctx context.Context, server *stream.Server, conn net.Conn) {
	// stream.Server.Serve leaves a stream that ended cleanly open
	defer func() { _ = conn.Close() }()
	logger := safe.Logger(l.options.logger)
	panicked := safe.Catch(func() {
		if err := server.Serve(ctx, conn, conn); err != nil && ctx.Err() == nil {
			logger.WarnContext(ctx, "connection failed", slog.Any("error", err))
		}
	})
	if panicked != nil {
		logger.ErrorContext(ctx, "connection panicked",
			slog.String("panic", panicked.What()), slog.String("stack", safe.Sites(panicked.Stack)))
	}
}

// Close closes a Listener that was never served and removes its socket. After Serve,
// which does both itself, and after another Close it does nothing.
func (l *Listener) Close() error {
	if !l.take() {
		return nil
	}
	l.remove()
	if err := l.net.Close(); err != nil {
		return fmt.Errorf("socket: %w", err)
	}
	return nil
}

// take reports whether the caller is the first who may use the listener.
func (l *Listener) take() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	first := !l.used
	l.used = true
	return first
}

// remove removes the socket, unless another file is at its path by now. The caller
// closes the socket only after this: an open one keeps its number, by which it is told
// from a new one that another Listener made at the same path.
func (l *Listener) remove() {
	now, err := os.Lstat(l.path)
	if err != nil || !os.SameFile(l.file, now) {
		return
	}
	if err := os.Remove(l.path); err != nil {
		safe.Logger(l.options.logger).Warn("socket not removed", slog.Any("error", err))
	}
}
