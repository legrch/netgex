package socket

import (
	"errors"
	"fmt"
	"net"
	"os"
)

// peerUser returns the user of the process at the other end. A test replaces it.
var peerUser = credentials

func currentUser() uint32 {
	return uint32(os.Geteuid()) //nolint:gosec // a user ID, where the package works at all
}

// sameUser fails unless the peer of conn is a process of the current user.
func sameUser(conn net.Conn) error {
	unix, ok := conn.(*net.UnixConn)
	if !ok {
		return errors.New("the connection is not of a Unix socket")
	}
	user, err := peerUser(unix)
	if err != nil {
		return fmt.Errorf("the user of the peer is unknown: %w", err)
	}
	if user != currentUser() {
		return errors.New("the peer is of another user")
	}
	return nil
}
