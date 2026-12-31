//go:build darwin

package socket

import (
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

func TestCredentials(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	user, err := credentials(unixConn(t, fds[0]))
	if err != nil || user != currentUser() {
		t.Errorf("the peer is %d, %v", user, err)
	}
	if err := unix.Close(fds[1]); err != nil {
		t.Fatal(err)
	}

	info, err := os.Lstat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if user, known := owner(info); !known || user != currentUser() {
		t.Errorf("the owner is %d, %t", user, known)
	}
}
